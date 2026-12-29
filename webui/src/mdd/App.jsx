import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import DialogHost from '../DialogHost.jsx'
import { createToastLifecycle } from '../toastLifecycle.js'
import { api, connectWs, setCsrf, setAuthToken, setAuthRole, resetClientCache } from './api.js'
import { clampViewForRole, isMemberRole, isOwnerRole, normalizePrincipalState } from './accessControl.js'
import Softphone from './views/Softphone.jsx'
import Messages from './views/Messages.jsx'
import HostAlerts from './views/HostAlerts.jsx'
import Esim from './views/Esim.jsx'
import { UnifiedOverview, DevicesPage, ImeiPoolPanel, EgressPage, NotificationsPage, SystemPage, DiagnosticsPage } from './views/UnifiedPages.jsx'
import { useI18n } from './i18n.jsx'
import { GlobalGoCallOverlay, useGoCallCoordinator } from '../goCallCoordinator.jsx'
import { liveStatusFromWsMessage, mergeLiveLineStatus } from './liveStatus.js'
import { consumeUpdateCompletion, updateProgressOutcome, matchUpdateProgress } from './updateProgress.js'
import { snapshotObservation, snapshotIsFresh, refreshObservationFromHeartbeat, shouldSkipFallbackRefresh } from './snapshotFreshness.js'
import { normalizeCoreAgentHealth } from './agentHealthPresentation.js'
import { correlateAgentFleet } from './agentFleet.js'

const NAV = [
  ['overview', 'Overview', '⌂'], ['devices', 'Devices', '▣'], ['imeis', 'IMEI Pool', '◈'], ['calls', 'Calls', '☎'],
  ['messages', 'Messages', '✉'], ['esim', 'eSIM', '◎'], ['egress', 'Network exits', '⇄'],
  ['notifications', 'Notifications', '◉'], ['settings', 'System settings', '⚙'], ['diagnostics', 'Diagnostics', '≣'],
]

// Each page is addressable as #/<key>, so a refresh (or a bookmark) lands on the same page
// instead of falling back to the overview. An unknown hash means the overview.
const viewFromHash = () => {
  const key = window.location.hash.replace(/^#\/?/, '')
  return NAV.some(([k]) => k === key) ? key : 'overview'
}

// GitHub's own abbreviation, so the console reads the same as the repository page: exact
// below a thousand, one decimal above it, and the decimal dropped once it stops adding
// precision (1000 -> 1k, 1250 -> 1.3k, 13300 -> 13.3k).
function starCount(value) {
  // An unreadable count is absent, not zero: Number(null) is 0, and rendering that would
  // claim the repository has no stars whenever GitHub could not be reached.
  if (value === null || value === undefined || value === '') return ''
  const count = Number(value)
  if (!Number.isFinite(count) || count < 0) return ''
  if (count < 1000) return String(count)
  const thousands = count / 1000
  return `${thousands >= 100 ? Math.round(thousands) : Number(thousands.toFixed(1))}k`
}

export default function App() {
  const { t, language } = useI18n()
  const [view, setView] = useState(viewFromHash); const [menuOpen, setMenuOpen] = useState(false)
  const [instances, setInstances] = useState([]); const [cards, setCards] = useState([]); const [devices, setDevices] = useState([]); const [agents, setAgents] = useState([])
  // Sessions live in memory, so signing in normally happens seconds after the control plane
  // restarted — while its first card scan is still running. Until that scan has answered,
  // an empty list means "not known yet", not "no devices".
  const [discovering, setDiscovering] = useState(true)
  const [selected, setSelected] = useState(null); const [toast, setToast] = useState(null)
  const snapshotEpoch = useRef(0)
  const [selectedDeviceId, setSelectedDeviceId] = useState(null)
  const [deviceTab, setDeviceTab] = useState('status')
  const [theme, setTheme] = useState(() => localStorage.getItem('theme') || 'auto')
  const [systemMeta, setSystemMeta] = useState({ version: '', repository_url: '' })
  const [updateOpen, setUpdateOpen] = useState(false)
  const [updateDialog, setUpdateDialog] = useState(null)
  const [authState, setAuthState] = useState(null)
  const wsEvents = useRef({ handlers: new Set() }); const toastTimer = useRef(null); const unifiedAvailable = useRef(false)
  const updateCompletionSeen = useRef('')
  const refreshInFlight = useRef(false)
  const [observation, setObservation] = useState(null)
  const observationRef = useRef(null)
  const [snapshotClock, setSnapshotClock] = useState(Date.now)
  const [transports, setTransports] = useState({ rest: 'unknown', ws: 'unknown' })
  const wsStateRef = useRef('unknown')
  const observeSnapshot = useCallback(snapshot => {
    const now = Date.now()
    const next = snapshotObservation(snapshot, now)
    if (next) {
      observationRef.current = next
      setObservation(next)
    }
    setSnapshotClock(now)
  }, [])
  const observeHeartbeat = useCallback(at => {
    const now = Date.now()
    const next = refreshObservationFromHeartbeat(observationRef.current, at, now)
    if (next) {
      observationRef.current = next
      setObservation(next)
    }
    setSnapshotClock(now)
  }, [])
  useEffect(() => {
    if (!authState?.authenticated) return
    const timer = setInterval(() => setSnapshotClock(Date.now()), 5000)
    return () => clearInterval(timer)
  }, [authState?.authenticated])

  useEffect(() => { document.documentElement.dataset.theme = theme; localStorage.setItem('theme', theme) }, [theme])
  // Keep the address bar on the current page without growing history, and follow the hash
  // when the user edits it or navigates back/forward (replaceState never fires hashchange,
  // so the two effects cannot feed each other).
  useEffect(() => {
    const wanted = `#/${view}`
    if (window.location.hash !== wanted) window.history.replaceState(null, '', wanted)
  }, [view])
  useEffect(() => {
    const onHash = () => setView(viewFromHash())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])
  const toastLifecycle = useMemo(() => createToastLifecycle({ setToast, timerRef: toastTimer }), [])
  const dismissToast = useCallback(() => toastLifecycle.dismiss(), [toastLifecycle])
  const showToast = useCallback(message => toastLifecycle.show(message), [toastLifecycle])
  useEffect(() => () => toastLifecycle.cleanup(), [toastLifecycle])
  const openUpdateDialog=useCallback(update=>{setSystemMeta(s=>({...s,update}));setUpdateDialog(update);setUpdateOpen(true)},[])
  const closeUpdateDialog=useCallback(()=>setUpdateOpen(false),[])
  const handleUpdateCompleted=useCallback(status=>{
    const completion=consumeUpdateCompletion(updateCompletionSeen.current,status)
    updateCompletionSeen.current=completion.key
    if(completion.notify)showToast(t('Updated to v{version}',{version:status.target||''}))
  },[showToast,t])
  const isOwner = isOwnerRole(authState)
  const isMember = isMemberRole(authState)
  const visibleNav = useMemo(
    () => (isOwner ? NAV : NAV.filter(([key]) => ['overview', 'calls', 'messages'].includes(key))),
    [isOwner],
  )

  const resetClientSessionState = useCallback(() => {
    resetClientCache()
    snapshotEpoch.current += 1
    observationRef.current = null
    wsStateRef.current = 'disconnected'
    unifiedAvailable.current = false
    setObservation(null)
    setInstances([])
    setCards([])
    setDevices([])
    setAgents([])
    setSelected(null)
    setSelectedDeviceId(null)
    setSystemMeta({ version: '', repository_url: '' })
    setDiscovering(true)
  }, [])

  const expireAuth = useCallback(() => {
    setCsrf('')
    setAuthToken('')
    resetClientSessionState()
    setAuthState(s => normalizePrincipalState({ ...s, configured: true, authenticated: false, csrf: '', token: '', role: '', principal_id: '' }))
  }, [resetClientSessionState])

  useEffect(() => {
    if (!authState?.authenticated) return
    const clamped = clampViewForRole(view, authState)
    if (clamped !== view) setView(clamped)
  }, [authState, view])

  const refresh = useCallback(async () => {
    if (refreshInFlight.current || !authState?.authenticated) return
    if (!isOwner && !isMember) return // Fail closed on unrecognized role
    refreshInFlight.current = true
    try {
      const epoch = snapshotEpoch.current
      const snapshot = await api.snapshot({ role: authState.role })
      setTransports(value => ({ ...value, rest: 'connected' }))
      if (snapshotEpoch.current !== epoch) return
      if (!snapshotObservation(snapshot, Date.now())) throw new Error('device_snapshot_unavailable')
      observeSnapshot(snapshot)
      unifiedAvailable.current = true
      setInstances(snapshot.instances || [])
      setCards(isOwner ? (snapshot.cards || []) : [])
      setDevices(isOwner ? (snapshot.devices || []) : [])
      if (isOwner && Array.isArray(snapshot.agents)) setAgents(snapshot.agents.map(a => normalizeCoreAgentHealth(a, snapshot.at)))
      else if (!isOwner) setAgents([])
      if (Number(snapshot.grant_revision || 0) > 0) {
        setAuthState(prev => prev && Number(prev.grant_revision || 0) !== Number(snapshot.grant_revision)
          ? { ...prev, grant_revision: Number(snapshot.grant_revision) }
          : prev)
      }
      setDiscovering(!!snapshot.discovering)
      setSelected(value => value && (snapshot.instances || []).some(item => String(item.id) === String(value)) ? value : null)
    } catch (error) {
      setTransports(value => ({ ...value, rest: 'disconnected' }))
      // Retain the last visible snapshot on a failed read; do not invent empty inventory.
      if (error?.status !== 401) showToast(error.message)
    } finally {
      refreshInFlight.current = false
    }
  }, [authState?.authenticated, authState?.role, isOwner, isMember, observeSnapshot, showToast])
  useEffect(()=>{
    window.addEventListener('mdd-auth-expired',expireAuth)
    return()=>window.removeEventListener('mdd-auth-expired',expireAuth)
  },[expireAuth])
  useEffect(()=>{
    api.authStatus().then(s=>{
      const norm = normalizePrincipalState(s)
      if(norm.csrf) setCsrf(norm.csrf)
      if(norm.token) setAuthToken(norm.token)
      setAuthRole(norm.role)
      setAuthState(norm)
    }).catch(()=>setAuthState(normalizePrincipalState({configured:true,authenticated:false})))
  },[])
  useEffect(()=>{ if(authState?.authenticated) refresh() },[authState?.authenticated, authState?.principal_id, authState?.role]) // eslint-disable-line react-hooks/exhaustive-deps
  useEffect(()=>{ if(!authState?.authenticated || !isOwner)return;
    const load=()=>api.systemStatus().then(value=>setSystemMeta(s=>({...s,...value}))).catch(()=>{})
    load(); const timer=setInterval(load,60*1000); return()=>clearInterval(timer) },[authState?.authenticated, isOwner])
  useEffect(()=>{if(!authState?.authenticated || !isOwner)return;const check=()=>api.checkUpdate().then(update=>setSystemMeta(s=>({...s,update}))).catch(()=>{});check();const timer=setInterval(check,6*60*60*1000);return()=>clearInterval(timer)},[authState?.authenticated, isOwner])
  // The self-update restarts the control plane, which drops the session mid-update — surface
  // the final outcome on the next sign-in instead.
  useEffect(()=>{if(!authState?.authenticated || !isOwner)return;api.updateProgress().then(s=>{
    const age=(Date.now()-Date.parse(s.updated_at || ''))/1000
    const outcome=updateProgressOutcome(s)
    if(outcome==='failed'&&age>=0&&age<1800)showToast(t('Update failed: {error}',{error:String(s.error_code||s.error||'').split('\n')[0].slice(0,160)}))
    else if(outcome==='complete'&&age>=0&&age<900)handleUpdateCompleted(s)
  }).catch(()=>{})},[authState?.authenticated,isOwner,handleUpdateCompleted,showToast,t])
  useEffect(()=>{
    if(!authState?.authenticated)return;
    const timer=setInterval(()=>{
      if(shouldSkipFallbackRefresh({wsState:wsStateRef.current,observation:observationRef.current,now:Date.now()}))return
      refresh()
    },30000);
    return()=>clearInterval(timer)
  },[refresh,authState?.authenticated])

  useEffect(()=>{
    if(!authState?.authenticated)return;
    const cleanup = connectWs(msg=>{
      if (msg.type === 'ws-lifecycle') {
        const nextWs = msg.event === 'open' ? 'connected' : 'disconnected'
        wsStateRef.current = nextWs
        setTransports(value => ({ ...value, ws: nextWs }))
      }
      if (msg.type === 'go.snapshot' && msg.snapshot) {
        if (!snapshotObservation(msg.snapshot, Date.now())) return
        observeSnapshot(msg.snapshot)
        unifiedAvailable.current = true
        ++snapshotEpoch.current
        setInstances(msg.snapshot.instances || [])
        setCards(isOwner ? (msg.snapshot.cards || []) : [])
        setDevices(isOwner ? (msg.snapshot.devices || []) : [])
        if (isOwner && Array.isArray(msg.snapshot.agents)) setAgents(msg.snapshot.agents.map(a => normalizeCoreAgentHealth(a, msg.snapshot.at)))
        else if (!isOwner) setAgents([])
        if (Number(msg.snapshot.grant_revision || 0) > 0) {
          setAuthState(prev => prev && Number(prev.grant_revision || 0) !== Number(msg.snapshot.grant_revision)
            ? { ...prev, grant_revision: Number(msg.snapshot.grant_revision) }
            : prev)
        }
        setSelected(value => value && (msg.snapshot.instances || []).some(item => String(item.id) === String(value)) ? value : null)
        setDiscovering(!!msg.snapshot.discovering)
      }
      if (msg.type === 'go.heartbeat') {
        observeHeartbeat(msg.at)
      }
      const liveStatus=liveStatusFromWsMessage(msg)
      if(liveStatus){
        const { facts, ...status } = liveStatus
        setInstances(list=>list.map(i=>String(i.id)===String(msg.instance)
          ? {...i, status, ...(facts ? { facts } : {})} : i))
        setDevices(list=>list.map(d=>String(d.instance_id)===String(msg.instance)
          ? mergeLiveLineStatus(d, status, facts) : d))
      }
      wsEvents.current.handlers.forEach(h=>h(msg))
    },expireAuth)
    return () => {
      wsStateRef.current = 'disconnected'
      cleanup()
    }
  },[authState?.authenticated,expireAuth,observeSnapshot,observeHeartbeat])
  const subscribe=useCallback(h=>{wsEvents.current.handlers.add(h);return()=>wsEvents.current.handlers.delete(h)},[])
  const callCoordinator = useGoCallCoordinator({
    enabled: !!authState?.authenticated && (isOwner || isMember),
    authState,
    instances,
    subscribe,
    showToast,
  })
  const baseFleetSummary = useMemo(
    () => correlateAgentFleet({ liveAgents: agents, devices, coreVersion: systemMeta.version }).summary,
    [agents, devices, systemMeta.version],
  )
  const fleetSummary = systemMeta.fleet_summary || baseFleetSummary
  useEffect(() => {
    const onAlerts = event => setSystemMeta(s => ({ ...s, host_alerts: event.detail || [] }))
    window.addEventListener('mdd-host-alerts', onAlerts)
    return () => window.removeEventListener('mdd-host-alerts', onAlerts)
  }, [])
  if (!authState) return <div className="auth-shell"><div className="auth-card"><h1>MDD Sim Gateway</h1><p>{t('Loading…')}</p></div></div>
  if (!authState.authenticated) return <AuthScreen configured={authState.configured} accountUsername={authState.username} t={t} onDone={result=>{resetClientSessionState(); const norm = normalizePrincipalState({...result, configured: true, authenticated: true}); if(norm.csrf) setCsrf(norm.csrf); if(norm.token) setAuthToken(norm.token); setAuthRole(norm.role); setView(clampViewForRole(viewFromHash(), norm)); setAuthState(norm)}} />
  if (!isOwner && !isMember) {
    return <div className="auth-shell"><div className="auth-card"><h1>MDD Sim Gateway</h1><p className="auth-error">{t('Unrecognized account role; access blocked fail-closed.')}</p><button className="primary" onClick={expireAuth}>{t('Sign out')}</button></div></div>
  }
  const activeView = clampViewForRole(view, authState)
  const sel=instances.find(i=>i.id===selected)
  const common={authState,devices,discovering,refreshDevices:refresh,instances,cards,agents,fleetSummary,selected:sel,setSelected,refresh,subscribe,showToast,setView:next=>setView(clampViewForRole(next, authState)),selectedDeviceId,setSelectedDeviceId,deviceTab,setDeviceTab,openUpdateDialog,setSystemMeta,callCoordinator}
  const content={
    overview:<UnifiedOverview {...common}/>, devices:isOwner ? <DevicesPage {...common}/> : <UnifiedOverview {...common}/>, imeis:isOwner ? <ImeiPoolPanel {...common}/> : <UnifiedOverview {...common}/>, calls:<Softphone {...common}/>,
    messages:<Messages {...common}/>, esim:isOwner ? <Esim {...common}/> : <UnifiedOverview {...common}/>, egress:isOwner ? <EgressPage {...common}/> : <UnifiedOverview {...common}/>,
    notifications:isOwner ? <NotificationsPage {...common}/> : <UnifiedOverview {...common}/>, settings:isOwner ? <SystemPage {...common}/> : <UnifiedOverview {...common}/>, diagnostics:isOwner ? <DiagnosticsPage {...common}/> : <UnifiedOverview {...common}/>,
  }[activeView]
  const issueUrl = `${(systemMeta.repository_url || 'https://github.com/lovitus/mdd-sim-gateway').replace(/\/$/, '')}/issues/new/choose`
  const hasCriticalHostAlert = Boolean(systemMeta.host_alerts?.some(a => a.severity === 'critical'))
  const hasAnyHostAlert = Boolean(systemMeta.host_alerts?.length)
  const hasCriticalFleet = Boolean(fleetSummary?.offline > 0 || fleetSummary?.storageCritical > 0)
  const hasWarnFleet = Boolean(fleetSummary?.storageWarning > 0 || fleetSummary?.healthAlerts > 0)
  const diagDot = (hasCriticalHostAlert || hasCriticalFleet) ? 'critical' : (hasAnyHostAlert || hasWarnFleet) ? 'warning' : ''
  const devicesDot = hasCriticalFleet ? 'critical' : hasWarnFleet ? 'warning' : ''
  return <div className="u-shell">
    <DialogHost language={language} />
    <GlobalGoCallOverlay coordinator={callCoordinator} translate={t} />
    <aside className={`u-sidebar ${menuOpen?'open':''}`}>
      <div className="u-brand"><img src="/logo.svg" alt="" /><div>MDD Sim Gateway<small>{t('4G + VoWiFi unified')}</small></div></div>
      <nav>{visibleNav.map(([key,label,icon])=><button key={key} className={activeView===key?'active':''} onClick={()=>{setView(key);setMenuOpen(false)}}><span>{icon}</span>{t(label)}{isOwner&&key==='devices'&&devicesDot&&<i className={`u-nav-dot ${devicesDot}`} aria-hidden="true" title={t('Agent fleet needs attention')}/>}{isOwner&&key==='diagnostics'&&diagDot&&<i className={`u-nav-dot ${diagDot}`} aria-hidden="true" title={t('The gateway host needs attention')}/>}</button>)}</nav>
      <div className="u-sidebar-foot"><div className="u-theme">{[['auto','◐'],['light','☀'],['dark','☾']].map(([k,x])=><button key={k} className={theme===k?'active':''} onClick={()=>setTheme(k)} title={t(k)}>{x}</button>)}</div><small>{isMember ? `${authState.username || authState.principal_id} · ${t('Family member')}` : (discovering&&!devices.length?t('Detecting devices…'):`${devices.length} ${t(devices.length === 1 ? 'device' : 'devices')}`)}</small>{isOwner && <><a className="u-feedback-link" href={issueUrl} target="_blank" rel="noreferrer"><span>◉</span>{t('Issues and suggestions')}<b>↗</b></a><div className="u-project-meta">{systemMeta.update?.update_available&&systemMeta.update?.release_url?<a className="u-version has-update" href={systemMeta.update.release_url} onClick={e=>{e.preventDefault();openUpdateDialog(systemMeta.update)}} title={t('New version available: v{version}',{version:systemMeta.update.latest})}><i />v{systemMeta.version}</a>:<span className="u-version">{systemMeta.version ? `v${systemMeta.version}` : '—'}</span>}<span className="u-repo-actions">{systemMeta.repository_url&&<><a href={systemMeta.repository_url} target="_blank" rel="noreferrer" aria-label="GitHub" title="GitHub"><svg viewBox="0 0 24 24" aria-hidden="true"><path fill="currentColor" d="M12 .7a11.5 11.5 0 0 0-3.64 22.4c.58.1.79-.25.79-.56v-2.23c-3.22.7-3.9-1.37-3.9-1.37-.52-1.34-1.29-1.69-1.29-1.69-1.05-.72.08-.71.08-.71 1.17.08 1.78 1.2 1.78 1.2 1.04 1.78 2.72 1.27 3.38.97.1-.75.4-1.27.74-1.56-2.57-.29-5.27-1.29-5.27-5.69 0-1.26.45-2.29 1.19-3.1-.12-.29-.52-1.47.11-3.06 0 0 .97-.31 3.16 1.18a10.9 10.9 0 0 1 5.75 0c2.19-1.49 3.16-1.18 3.16-1.18.63 1.59.23 2.77.11 3.06.74.81 1.19 1.84 1.19 3.1 0 4.42-2.71 5.39-5.29 5.68.42.36.79 1.07.79 2.16v3.2c0 .31.21.67.8.56A11.5 11.5 0 0 0 12 .7Z"/></svg></a><a className="u-star-link" href={systemMeta.repository_url} target="_blank" rel="noreferrer" aria-label={t('Star on GitHub')} title={t('Star on GitHub')}><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m12 2.7 2.75 5.58 6.16.9-4.46 4.34 1.05 6.13L12 16.76l-5.5 2.89 1.05-6.13-4.46-4.34 6.16-.9L12 2.7Z" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinejoin="round"/></svg><b>{starCount(systemMeta.update?.stars) || '—'}</b></a></>}</span></div></>}<button className="btn btn-ghost" onClick={async()=>{try{await api.authLogout()}finally{expireAuth()}}}>{t('Sign out')}</button></div>
    </aside>
    <button className="u-menu" onClick={()=>setMenuOpen(!menuOpen)}>☰</button>
    {menuOpen&&<button className="u-scrim" aria-label={t('Close menu')} onClick={()=>setMenuOpen(false)}/>}
    <main className="u-main"><header><div><h1>{t(NAV.find(x=>x[0]===activeView)?.[1]||activeView)}</h1><p>{t(`page.${activeView}.subtitle`)}</p></div><div className="u-live"><span className="u-dot" />{isMember ? t('Communication access') : (unifiedAvailable.current?t('Live device control'):t('Compatibility view'))}</div></header>
      <div className="u-content">{!snapshotIsFresh(observation, snapshotClock) && <div role="status" className="u-note" style={{ color: 'var(--warning, #996600)' }}><b>{t('Current device state is unconfirmed')}</b><p>{t('Last valid observation')}: {observation ? new Date(observation.observedAt).toLocaleString() : '—'}</p><small>REST: {t(transports.rest)} · WebSocket: {t(transports.ws)}</small></div>}{isOwner && <HostAlerts/>}{content}</div></main>
    {toast&&<div className="u-toast" key={toast.id} role="status" style={{ display: 'flex', gap: 12, alignItems: 'center' }}>
      <span style={{ minWidth: 0, overflowWrap: 'anywhere' }}>{toast.message}</span>
      <button type="button" className="btn btn-ghost" aria-label={t('Dismiss')} title={t('Dismiss')} onClick={dismissToast} style={{ flexShrink: 0, background: 'transparent', color: 'inherit' }}>×</button>
    </div>}
    {updateOpen&&updateDialog&&<UpdateModal update={updateDialog} current={systemMeta.version} t={t} onClose={closeUpdateDialog} onCompleted={handleUpdateCompleted}/>}
  </div>
}

function UpdateModal({ update, current, t, onClose, onCompleted }) {
  const [mode,setMode] = useState('checking')
  const [phase,setPhase] = useState('')
  const [target,setTarget] = useState(update.latest)
  const [error,setError] = useState('')
  const [watch,setWatch] = useState(0)
  const [observing,setObserving] = useState(false)
  const primaryAction = useRef(null)
  const expected = useRef('')
  const uncertain = useRef(null)
  const previous = useRef('')
  const submitting = useRef(false)
  const mounted = useRef(true)
  const completed = useRef(onCompleted)
  completed.current = onCompleted
  const canClose = !submitting.current
  useEffect(() => {mounted.current=true;return () => {mounted.current=false}}, [])
  useEffect(() => {if (mode === 'confirm') primaryAction.current?.focus()}, [mode])
  useEffect(() => {
    const key = event => {if (event.key === 'Escape' && canClose) onClose()}
    window.addEventListener('keydown',key)
    return () => window.removeEventListener('keydown',key)
  }, [onClose,canClose])
  useEffect(() => {
    let stopped=false,timer,delay=30000
    const deadline=Date.now()+600000
    setObserving(true)
    const tick=async () => {
      if (stopped) return
      let continuing=false
      try {
        const status=await api.updateProgress()
        if (stopped) return
        const decision=matchUpdateProgress(status,expected.current,uncertain.current)
        if (!decision.accepted) {
          setMode('unknown');setError(decision.code)
          continuing=Boolean(uncertain.current)
        } else {
          previous.current=status.operation_id || ''
          if (uncertain.current) {expected.current=decision.operation;uncertain.current=null}
          const active=['requested','running'].includes(status.state)
          if (active || status.state === 'unknown' && status.operation_id || expected.current || !update.update_available && status.operation_id) {
            if (!expected.current) expected.current=status.operation_id
            setTarget(status.target || update.latest);setPhase(status.phase || status.state)
            if (decision.outcome === 'complete') {setMode('complete');completed.current?.(status)}
            else if (decision.outcome === 'failed') {setMode('failed');setError(status.error_code || status.error || '')}
            else if (active) {setMode('working');setError('');continuing=true}
            else {setMode('unknown');setError(status.error_detail || status.error_code || 'update_state_unknown')}
          } else {setMode('confirm');setError('')}
        }
      } catch (failure) {
        if (stopped) return
        setError(failure.message)
        setMode(failure.status === 401 ? 'restarting' : 'unknown')
        continuing=failure.status !== 401
      }
      if (!stopped && continuing && Date.now()+delay <= deadline) {
        timer=setTimeout(tick,delay);delay=Math.min(delay*2,240000)
      } else if (!stopped) {
        setObserving(false)
        if (continuing) {setMode('unknown');setError('update_observation_timeout')}
      }
    }
    void tick()
    return () => {stopped=true;clearTimeout(timer)}
  }, [watch,update.latest])
  const begin=async () => {
    if (submitting.current || mode !== 'confirm' || !update.comparison_known || !update.update_available) return
    submitting.current=true;setError('');setPhase('requested');setMode('working')
    try {
      const result=await api.applyUpdate(update.latest)
      if (!result.operation_id) throw new Error('update_operation_identity_missing')
      expected.current=result.operation_id
      if (mounted.current) setWatch(value=>value+1)
    } catch (failure) {
      if (!mounted.current) return
      setError(failure.message)
      if (!failure.status || failure.status>=500) {
        uncertain.current={previous:previous.current,target:update.latest}
        setMode('unknown');setWatch(value=>value+1)
      } else setMode('failed')
    } finally {submitting.current=false}
  }
  const mute = { fontSize: 12, color: 'var(--text-mute)' }
  return (
    <div className="u-modal-backdrop" onClick={canClose ? onClose : undefined}>
      <div className="card u-update-modal" role="dialog" aria-modal="true" aria-labelledby="update-dialog-title" onClick={(e) => e.stopPropagation()}>
        {mode === 'confirm' && <>
          <div id="update-dialog-title" style={{ fontWeight: 700, fontSize: 16, marginBottom: 6 }}>{update.update_available ? t('New version available: v{version}', { version: update.latest }) : t('Software update')}</div>
          <div style={{ ...mute, marginBottom: 12 }}>{current} {update.latest ? `→ ${update.latest}` : ''}</div>
          {update.notes && <>
            <div style={{ ...mute, marginBottom: 4 }}>{t('Release notes')}</div>
            <div style={{ maxHeight: '40vh', overflowY: 'auto', whiteSpace: 'pre-wrap', fontSize: 13, lineHeight: 1.5, border: '1px solid var(--border, #8883)', borderRadius: 8, padding: '8px 10px', marginBottom: 12 }}>{update.notes}</div>
          </>}
          <p style={{ ...mute, margin: '0 0 14px' }}>{t('Install the verified release? Services may restart and require signing in again.')}</p>
          <div className="u-modal-actions">
            <button className="btn btn-ghost" onClick={onClose}>{t('Cancel')}</button>
            <a className="btn btn-ghost" href={update.release_url} target="_blank" rel="noreferrer">{t('Release page')}</a>
            <button ref={primaryAction} className="btn btn-primary" disabled={!update.comparison_known || !update.update_available} onClick={begin}>{t('Update now')}</button>
          </div>
        </>}
        {(mode === 'working' || mode === 'restarting' || mode === 'checking') && <>
          <div style={{ fontWeight: 700, fontSize: 16, marginBottom: 10 }}>{t('Updating to v{version}…', { version: target })}</div>
          <p style={{ fontSize: 13, margin: '0 0 6px' }}>
            {mode === 'restarting' ? t('Sign in again to read the update result.') : phase || t('Checking…')}
          </p>
          <p style={{ ...mute, margin: 0 }}>{t('Keep the gateway powered on. This can take a few minutes.')}</p>
        </>}
        {mode === 'unknown' && <div role="alert"><h3>{t('Update outcome unknown')}</h3><p>{error}</p><button className="btn btn-ghost" disabled={observing} onClick={() => setWatch(value=>value+1)}>{t('Refresh status')}</button><button className="btn btn-ghost" onClick={onClose}>{t('Close')}</button></div>}
        {mode === 'complete' && <>
          <div style={{ fontWeight: 700, fontSize: 16, marginBottom: 10 }}>{t('Updated to v{version}', { version: target })}</div>
          <div className="u-modal-actions"><button className="btn btn-primary" onClick={onClose}>{t('Close')}</button></div>
        </>}
        {mode === 'failed' && <>
          <div style={{ fontWeight: 700, fontSize: 16, marginBottom: 10 }}>{t('Update failed')}</div>
          {error && <div style={{ maxHeight: '30vh', overflowY: 'auto', whiteSpace: 'pre-wrap', fontSize: 12, lineHeight: 1.5, border: '1px solid var(--border, #8883)', borderRadius: 8, padding: '8px 10px', marginBottom: 12, wordBreak: 'break-all' }}>{error}</div>}
          <div className="u-modal-actions">
            <button className="btn btn-ghost" onClick={onClose}>{t('Cancel')}</button>
            <button className="btn btn-primary" onClick={() => {expected.current='';uncertain.current=null;setWatch(value=>value+1)}}>{t('Review update')}</button>
          </div>
        </>}
      </div>
    </div>
  )
}

function AuthScreen({ accountUsername, t, onDone }) {
  const [username,setUsername]=useState(accountUsername || 'admin'); const [password,setPassword]=useState(''); const [error,setError]=useState(''); const [busy,setBusy]=useState(false); const [retry,setRetry]=useState(0)
  useEffect(()=>{if(!retry)return;const timer=setInterval(()=>setRetry(v=>Math.max(0,v-1)),1000);return()=>clearInterval(timer)},[retry])
  const submit=async()=>{if(busy||retry||!username.trim()||!password)return;setError('');setBusy(true);try{onDone(await api.authLogin(username,password))}catch(err){if(err.status===429){const seconds=Math.max(1,Number(err.data?.retry_after)||60);setRetry(seconds);setError(t('Too many attempts. Try again in {seconds} seconds.',{seconds}))}else setError(err.message)}finally{setBusy(false)}}
  return <div className="auth-shell"><form className="auth-card" onSubmit={e=>{e.preventDefault();submit()}}><div className="auth-brand"><div className="auth-mark">M</div><h1>MDD Sim Gateway</h1></div><p>{t('Sign in to manage the gateway')}</p><label>{t('Username')}<input value={username} onChange={e=>setUsername(e.target.value.trimStart())} autoComplete="username" required /></label><label>{t('Password')}<input type="password" value={password} onChange={e=>setPassword(e.target.value)} autoComplete="current-password" minLength="1" required /></label>{error&&<p className="auth-error">{retry?t('Too many attempts. Try again in {seconds} seconds.',{seconds:retry}):error}</p>}<button type="submit" className="primary" disabled={busy||retry>0||!username.trim()||!password}>{retry?t('Try again in {seconds}s',{seconds:retry}):t(busy?'Please wait…':'Sign in')}</button></form></div>
}
