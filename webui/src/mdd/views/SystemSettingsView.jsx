import { dialogs } from '../../dialogs.js'
import React, { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../api.js'
import { useI18n } from '../i18n.jsx'
import Logs from './Logs.jsx'
import AgentCredentials from './AgentCredentials.jsx'
import Maintenance from './Maintenance.jsx'
import AdvancedDiagnostics from './AdvancedDiagnostics.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'
import AgentFleetPanel from './AgentFleetPanel.jsx'
import FamilyAccessPanel from './FamilyAccessPanel.jsx'
import UsageLedgerPanel from './UsageLedgerPanel.jsx'
import { Badge, Empty, LineVerificationPanel, capability, deviceIdentityLine, deviceTitle } from './DeviceControlViews.jsx'

function AuditHistory() {
  const {t}=useI18n()
  const [entries,setEntries]=useState(null),[error,setError]=useState(''),[busy,setBusy]=useState(false)
  const pending=useRef(false)
  const load=async()=>{
    if(pending.current)return
    pending.current=true;setBusy(true);setError('')
    try{const result=await api.adminAudit();setEntries(result.entries)}catch(error){setError(error.message)}
    finally{pending.current=false;setBusy(false)}
  }
  return <>
    <h3>{t('Administrative operations')}</h3>
    <button className="btn btn-ghost" disabled={busy} onClick={load}>{t(busy?'Loading':'Read recent operations')}</button>
    {error&&<p role="alert" className="u-error">{error}</p>}
    {entries&&<div style={{maxHeight:320,overflowY:'auto'}}>{entries.length===0?<p>{t('No records')}</p>:entries.map((entry,index)=><div className="u-detail" key={`${entry.at}:${index}`} style={{flexWrap:'wrap'}}>
      <span>{new Date(entry.at).toLocaleString()} · {entry.client}</span><b>{entry.status}</b>
      <code style={{flexBasis:'100%',minWidth:0,overflowWrap:'anywhere'}}>{entry.method} · {entry.route}</code>
    </div>)}</div>}
  </>
}

export function SystemPage({ showToast, openUpdateDialog, instances, cards, devices, agents, callCoordinator, setSelected, setView }) {
  const { t, language, setLanguage } = useI18n(); const [s, setS] = useState(null); const [tab, setTab] = useState('general'); const [status, setStatus] = useState(null); const [update,setUpdate]=useState(null); const [checking,setChecking]=useState(false); const [passwordForm,setPasswordForm]=useState({current:'',next:'',confirm:''})
  const [settingsError,setSettingsError] = useState('')
  const [settingsBusy,setSettingsBusy] = useState(false)
  const settingsLock = useRef(false)
  const loadStatus = () => api.systemRuntime().then(value => setStatus({...value,version:value.build_version || value.module_version || ''})).catch(error => showToast(error.message))
  useEffect(() => { api.settings().then(setS).catch(error => setSettingsError(error.message)); loadStatus() }, [])
  if (!s) return settingsError ? <p role="alert" className="u-error">{settingsError}<button className="btn btn-ghost" onClick={() => api.settings().then(value => {setS(value);setSettingsError('')}).catch(error => setSettingsError(error.message))}>{t('Retry')}</button></p> : <p>{t('Loading')}…</p>
  const tabs = [['general', t('General')], ['web', t('Web access')], ['voice', t('Calls & VoWiFi')], ['access', t('Family & Access')], ['usage', t('Usage & CDR')], ['verification', language === 'zh' ? '验证与排障' : 'Verification'], ['security', t('Security')], ['backup', t('Backup & updates')], ['maintenance', t('Maintenance')]]
  const saveDomain = async domain => {
    if (settingsLock.current) return
    if(domain==='hardware' && !(await dialogs.confirm(t(s.hardware?.modem_backend==='serial'?'serialModeEnableConfirm':'serialModeDisableConfirm'))))return
    settingsLock.current = true;setSettingsBusy(true);setSettingsError('')
    try {setS(await api.saveSettings(s,domain));showToast(t('Saved'))}
    catch (error) {setSettingsError(error.message)}
    finally {settingsLock.current = false;setSettingsBusy(false)}
  }
  const save = () => saveDomain(tab)
  const saveRekey = async () => {
    if(settingsLock.current)return
    settingsLock.current=true;setSettingsBusy(true);setSettingsError('')
    try {setS(await api.saveRekeySettings(s));showToast(t('Rekey default saved; Apply is required.'))}
    catch(error){setSettingsError(error.message)}
    finally{settingsLock.current=false;setSettingsBusy(false)}
  }
  const applyRekey = async () => {
    if(settingsLock.current || !(await dialogs.confirm(t('Apply this exact catalog revision to VoWiFi Providers? Changed lines may restart.'))))return
    settingsLock.current=true;setSettingsBusy(true);setSettingsError('')
    try {const result=await api.applyProviderConfig(s.__catalog_revision);showToast(result.state+' · '+(result.code || ''))}
    catch(error){setSettingsError(error.message)}
    finally{settingsLock.current=false;setSettingsBusy(false)}
  }
  const action = async () => { try { await api.createBackup(); showToast(t('Backup download started')); loadStatus() } catch (e) { showToast(e.message) } }
  const checkUpdate=async()=>{if(settingsLock.current)return;settingsLock.current=true;setSettingsBusy(true);setChecking(true);try{const result=await api.checkUpdate(true);setUpdate(result);showToast(result.error_code || result.error || t(result.comparison_known === false ? 'Unknown' : result.update_available ? 'Update available' : 'Already up to date'))}catch(e){setUpdate(previous=>({...previous,ok:false,update_available:false,error_code:e.code||'update.error.unavailable'}));showToast(e.message)}finally{settingsLock.current=false;setSettingsBusy(false);setChecking(false)}}
  const changePassword=async()=>{if(passwordForm.next!==passwordForm.confirm){showToast(t('Passwords do not match'));return}try{await api.authPassword(passwordForm.current,passwordForm.next);window.location.reload()}catch(e){showToast(e.message)}}
  return <div className="u-page">{settingsError && <p role="alert" className="u-error">{settingsError}</p>}{(s.__load_errors || []).map(error => <p key={error.source} role="alert" className="u-error">{t(error.source)}: {error.code}</p>)}{s.__load_errors?.length > 0 && <button className="btn btn-ghost" disabled={settingsBusy} onClick={async () => {if(settingsLock.current)return;settingsLock.current=true;setSettingsBusy(true);try{setS(await api.settings());setSettingsError('')}catch(error){setSettingsError(error.message)}finally{settingsLock.current=false;setSettingsBusy(false)}}}>{t('Reload settings (discard edits)')}</button>}<div className="u-tabs">{tabs.map(([k, l]) => <button key={k} className={tab === k ? 'active' : ''} onClick={() => setTab(k)}>{l}</button>)}</div><div className="card u-panel">
    {tab === 'general' && <><h2>{t('General')}</h2><div className="u-form-grid"><div><label>{t('Language')}</label><select value={language} onChange={e => setLanguage(e.target.value)}><option value="zh">中文</option><option value="en">English</option></select></div><div><label>{t('Timezone')}</label><input disabled={settingsBusy || !s.__general_supported} list="timezones" value={s.timezone || ''} onChange={e => setS({ ...s, timezone: e.target.value })} /><datalist id="timezones"><option>Asia/Shanghai</option><option>Europe/London</option><option>America/New_York</option><option>America/Los_Angeles</option><option>Asia/Tokyo</option><option>UTC</option></datalist></div></div>
    <fieldset disabled={settingsBusy || !s.__device_defaults_supported}>
      {!s.__device_defaults_supported && <legend>{t('Not available in the current Go settings API')}</legend>}
      <h3>{t('New device defaults')}</h3>
      <label><input type="checkbox" className="u-toggle" checked={s.device_defaults?.cellular_enabled===true} onChange={e=>setS({...s,device_defaults:{...s.device_defaults,cellular_enabled:e.target.checked}})}/>{t('Enable 4G for newly detected modems')}</label>
      <label><input type="checkbox" className="u-toggle" checked={s.device_defaults?.vowifi_enabled===true} onChange={e=>setS({...s,device_defaults:{...s.device_defaults,vowifi_enabled:e.target.checked}})}/>{t('Enable VoWiFi for newly detected modems')}</label>
      <button className="btn btn-ghost" onClick={()=>saveDomain('device-defaults')}>{language==='zh'?'保存新设备默认值':'Save new device defaults'}</button>
    </fieldset>
    <fieldset disabled={settingsBusy || !s.__hardware_supported}>{!s.__hardware_supported && <legend>{s.__hardware_error || t('Not available in the current Go settings API')}</legend>}<h3>{t('Hardware')}</h3><label><input type="checkbox" className="u-toggle" ref={node => {if(node)node.indeterminate=!s.__hardware_supported}} aria-checked={s.__hardware_supported?s.hardware?.modem_backend==='serial':'mixed'} checked={s.hardware?.modem_backend==='serial'} onChange={e => {
      const serial = e.target.checked
      setS({ ...s, hardware: { ...s.hardware, modem_backend: serial ? 'serial' : 'auto' } })
    }} />{t('VoWiFi-only mode (do not run ModemManager)')}</label><p role="status" className="u-hint">{s.__hardware_detail?t(s.__hardware_detail):s.__hardware_runtime==='not_observed'?(language==='zh'?'运行模式尚未确认':'Runtime mode not confirmed'):s.__hardware_runtime}</p><button className="btn btn-ghost" onClick={()=>saveDomain('hardware')}>{language==='zh'?'保存并切换宿主模式':'Save and switch host mode'}</button></fieldset></>}
    {tab === 'web' && <fieldset disabled={settingsBusy || !s.__web_supported}>{!s.__web_supported && <legend>{t('Startup configuration; editing is not available')}</legend>}{s.__web_restart_required && <p role="status" className="u-note">{t('Web access changes require a Core restart.')}</p>}<h2>{t('Web access')}</h2><label><input type="checkbox" disabled className="u-toggle" ref={node => {if(node)node.indeterminate=typeof s.tls?.self_signed!=='boolean'}} aria-checked={typeof s.tls?.self_signed==='boolean'?s.tls.self_signed:'mixed'} checked={s.tls?.self_signed===true} onChange={e => setS({ ...s, tls: { ...s.tls, self_signed: e.target.checked } })} />{t('Use self-signed certificate')}</label><div className="u-form-grid"><div><label>{t('Bind address')}</label><input value={s.bind || ''} onChange={e => setS({ ...s, bind: e.target.value })} /></div><div><label>{t('HTTPS port')}</label><input type="number" value={s.http_port ?? ''} onChange={e => setS({ ...s, http_port: +e.target.value })} /></div><div><label>{t('Domain')}</label><input disabled value={s.tls?.domain || ''} onChange={e => setS({ ...s, tls: { ...s.tls, domain: e.target.value } })} /></div><div><label>{t('Certificate path')}</label><input value={s.tls?.cert_path || ''} onChange={e => setS({ ...s, tls: { ...s.tls, cert_path: e.target.value } })} /></div><div><label>{t('Private key path')}</label><input value={s.tls?.key_path || ''} onChange={e => setS({ ...s, tls: { ...s.tls, key_path: e.target.value } })} /></div></div></fieldset>}
    {tab === 'voice' && <><h2>{t('Calls & VoWiFi')}</h2><div className="u-form-grid"><div><label>{t('VoWiFi outgoing call timeout (seconds)')}</label><input type="number" min="5" max="180" disabled={settingsBusy || !s.__ring_timeout_supported} value={s.ring_timeout ?? ''} onChange={event => setS({...s,ring_timeout:Number(event.target.value)})}/></div></div><fieldset disabled={settingsBusy || !s.__retry_supported}>{!s.__retry_supported && <legend>{t('Not available in the current Go settings API')}</legend>}<div className="u-form-grid"><div><label>{t('Max retries')}</label><input type="number" min="1" value={s.retry?.max ?? ''} onChange={e => setS({ ...s, retry: { ...s.retry, max: +e.target.value } })} /></div><div><label>{t('Seconds per attempt')}</label><input type="number" min="5" value={s.retry?.interval ?? ''} onChange={e => setS({ ...s, retry: { ...s.retry, interval: +e.target.value } })} /></div>
    </div></fieldset><div className="u-form-grid"><div><label htmlFor="cellular-audio-buffer-ms">{t('Call audio buffer limit (ms)')}</label><input id="cellular-audio-buffer-ms" disabled={settingsBusy || !s.__voice_supported} type="number" min="100" max="2000" step="1" value={s.cellular_audio_buffer_ms ?? ''} onChange={e => setS({ ...s, cellular_audio_buffer_ms: +e.target.value })} /><p className="u-hint">{t('Call audio buffer hint')}</p></div>
    </div><div className="u-form-grid"><div><label>{t('CHILD rekey minutes (0 disables)')}</label><input type="number" min="0" max="1440" disabled={settingsBusy || !s.__rekey_supported} value={s.rekey?.minutes ?? ''} onChange={event=>setS({...s,rekey:{...s.rekey,minutes:Number(event.target.value)}})}/></div><div><label>{t("IKE rekey minutes (0 disables)")}</label><input type="number" min="0" max="1440" disabled={settingsBusy || !s.__ike_rekey_supported} value={s.rekey?.ikeMinutes ?? ""} onChange={event=>setS({...s,rekey:{...s.rekey,ikeMinutes:Number(event.target.value)}})}/></div></div><div className="u-inline"><button className="btn btn-ghost" disabled={settingsBusy || !s.__rekey_supported} onClick={saveRekey}>{t('Save rekey default')}</button><button className="btn btn-ghost" disabled={settingsBusy || !s.__rekey_supported || s.rekey?.minutes !== s.__saved_rekey_minutes || (s.__ike_rekey_supported && s.rekey?.ikeMinutes !== s.__saved_ike_rekey_minutes)} onClick={applyRekey}>{t('Apply saved catalog')}</button></div></>}
    {tab === 'access' && <FamilyAccessPanel instances={instances} showToast={showToast} />}
    {tab === 'usage' && <UsageLedgerPanel instances={instances} />}
    {tab === 'verification' && <LineVerificationPanel instances={instances} cards={cards} devices={devices} agents={agents} callCoordinator={callCoordinator} setSelected={setSelected} setView={setView} showToast={showToast} />}
    {tab === 'security' && <>
      <h2>{t('Security')}</h2>
      <div className="u-detail"><span>{t('HTTPS')}</span><b>{status?.public?.transport ? t(status.public.transport === 'https+wss' ? 'Enabled' : 'Disabled') : t('Unknown')}</b></div>
      <div className="u-detail"><span>{t('Certificate mode')}</span><b>{typeof status?.public?.certificate?.self_signed==='boolean' ? t(status.public.certificate.self_signed?'Self-signed':'Non-self-signed') : '—'}</b></div>
      <div className="u-detail"><span>{t('Certificate expiry')}</span><b>{Number.isFinite(Date.parse(status?.public?.certificate?.not_after)) ? new Date(status.public.certificate.not_after).toLocaleString() : '—'}</b></div>
      {status?.public?.tls_fingerprint_sha256 && <div className="u-detail"><span>{t('TLS 证书 SHA-256 指纹')}</span><div className="u-inline"><code style={{fontSize:'12px',wordBreak:'break-all'}}>{status.public.tls_fingerprint_sha256}</code><button className="btn btn-ghost" style={{padding:'2px 8px',fontSize:'12px'}} onClick={() => { navigator.clipboard.writeText(status.public.tls_fingerprint_sha256); showToast(t('Copied')) }}>{t('Copy')}</button></div></div>}

      <AgentCredentials showToast={showToast} fingerprint={status?.public?.tls_fingerprint_sha256} releaseVersion={status?.version || '2.3.0'} />
      <h3>{t('Change administrator password')}</h3><div className="u-form-grid"><div><label>{t('Current password')}</label><input type="password" autoComplete="current-password" value={passwordForm.current} onChange={e=>setPasswordForm({...passwordForm,current:e.target.value})}/></div><div><label>{t('New password (at least 10 characters)')}</label><input type="password" autoComplete="new-password" minLength="10" value={passwordForm.next} onChange={e=>setPasswordForm({...passwordForm,next:e.target.value})}/></div><div><label>{t('Confirm password')}</label><input type="password" autoComplete="new-password" minLength="10" value={passwordForm.confirm} onChange={e=>setPasswordForm({...passwordForm,confirm:e.target.value})}/></div></div><button className="btn btn-ghost" disabled={!passwordForm.current||passwordForm.next.length<10||!passwordForm.confirm} onClick={changePassword}>{t('Change password')}</button><fieldset disabled={settingsBusy || !s.__security_supported}>{!s.__security_supported && <legend>{t('Not available in the current Go settings API')}</legend>}<label><input type="checkbox" className="u-toggle" ref={node => {if(node)node.indeterminate=!s.__security_supported}} aria-checked={s.__security_supported ? s.security?.audit_enabled === true : 'mixed'} checked={s.security?.audit_enabled === true} onChange={e => setS({ ...s, security: { ...s.security, audit_enabled: e.target.checked } })} />{t('Record administrative operations')}</label><label>{t('Trusted audit proxies (IP/CIDR, comma-separated)')}</label><input value={(s.security?.trusted_proxies || []).join(', ')} onChange={e => setS({ ...s, security: { ...s.security, trusted_proxies: e.target.value.split(',').map(x => x.trim()).filter(Boolean) } })} /></fieldset>{s.__security_supported && <AuditHistory />}</>}

    {tab === 'backup' && <>
      <div className="u-card-head"><div><h2>{t('Backup & updates')}</h2></div><button className="btn btn-primary" onClick={() => action('backup')}>{t('Download durable state backup')}</button></div>
      <div className="u-detail"><span>{t('Running version')}</span><b>{status?.version || '—'}</b></div>
      <fieldset disabled={settingsBusy || !s.__updates_supported}>{!s.__updates_supported && <legend>{t('Not available in the current Go settings API')}</legend>}<h3>{t('Update connection')}</h3>
      <p className="u-note">{t('Automatic tries a direct connection first, then the available proxy library entries. The route that passes the check is reused for the download.')}</p>
      <div className="u-form-grid">
        <div><label>{t('Connection')}</label><select value={s.updates?.proxy_mode || ''} onChange={e => setS({ ...s, updates: { proxy_mode: e.target.value, proxy_profile_id: e.target.value === 'library' ? (s.updates?.proxy_profile_id || '') : '' } })}><option value="" disabled>—</option><option value="auto">{t('Automatic — direct, then proxy library')}</option><option value="direct">{t('Direct only')}</option><option value="library">{t('Specified proxy')}</option></select></div>
        {s.updates?.proxy_mode === 'library' && <div><label>{t('Proxy')}</label><select value={s.updates?.proxy_profile_id || ''} onChange={e => setS({ ...s, updates: { proxy_mode: 'library', proxy_profile_id: e.target.value } })}><option value="">{t('Select a proxy…')}</option>{Object.entries(s.proxy?.profiles || {}).map(([id, profile]) => <option key={id} value={id}>{profile.name || t('Unnamed proxy')}{profile.unavailable ? ` (${t('Unavailable')})` : ''}</option>)}</select></div>}
      </div>
      {s.updates?.proxy_mode === 'library' && <p className="u-note">{t('SOCKS5 entries connect directly. Subscription and node entries reuse a ready country exit assigned to that proxy.')}</p>}
      </fieldset>
      <div className="u-detail"><span>{t('Software updates')}</span><div className="u-inline"><b>{update?.latest ? `v${update.latest}` : t(update ? 'Update check failed' : 'Not checked')}</b><button className="btn btn-ghost" disabled={checking || settingsBusy || (s.__updates_supported && (s.updates?.proxy_mode!==s.__saved_updates?.proxy_mode || (s.updates?.proxy_profile_id || '')!==(s.__saved_updates?.proxy_profile_id || '')))} onClick={checkUpdate}>{t(checking?'Checking…':'Check for updates')}</button></div></div>
      <button className="btn btn-ghost" onClick={() => openUpdateDialog(update || {latest:'',comparison_known:false,update_available:false})}>{t('Update status')}</button>
      {update?.update_available&&<div className="u-note u-update-note"><span>{t('A new version is available. Review the release notes before updating.')}</span><button className="btn btn-primary" onClick={()=>openUpdateDialog(update)}>{t('Review update')}</button></div>}
      {update&&!update.ok&&<p className="u-error">{t(update.error_code||update.error)}</p>}
      {update?.ok&&update.network&&<div className="u-detail"><span>{t('Verified update route')}</span><b>{update.network.proxy_mode==='direct'?t('Direct only'):s.proxy?.profiles?.[update.network.proxy_profile_id]?.name||update.network.proxy_profile_id}</b></div>}
    </>}
    {tab === 'maintenance' && <Maintenance showToast={showToast} />}
  </div>{['general','voice','security','backup','web'].includes(tab) && <button className="btn btn-primary" disabled={settingsBusy || (tab === 'web' ? !s.__web_supported : tab === 'general' ? !s.__general_supported : tab === 'security' ? !s.__security_supported : tab === 'backup' ? !s.__updates_supported : !s.__voice_supported)} onClick={save}>{t(tab === 'web' ? 'Save Web access settings' : tab === 'voice' ? 'Save call and VoWiFi settings' : tab === 'security' ? 'Save audit settings' : tab === 'backup' ? 'Save update networking' : 'Save')}</button>}</div>
}

const HOST_ALERT_TEXT = {
  undervoltage_now: 'Power is browning out right now. The network port, cellular module and card reader share this supply rail, so every line drops at the same instant.',
  undervoltage_seen: 'Under-voltage has been detected on this host. Every line drops at the moment it happens.',
  throttled_now: 'The CPU is being throttled or frequency-capped.',
  temperature_high: 'Host temperature is high enough to throttle.',
  disk_critical: 'The disk is nearly full; history and runtime state may fail to write.',
  disk_low: 'Disk space is running low.',
  swap_pressure: 'Swap is being paged actively; on an SD card this slows every operation and times out status reads.',
  default_route_changed: 'The default route moved between uplinks, changing the source address every outbound connection uses.',
}

function formatDuration(seconds, t) {
  const days = Math.floor(seconds / 86400), hours = Math.floor((seconds % 86400) / 3600)
  return days ? t('{days}d {hours}h', { days, hours }) : t('{hours}h {minutes}m', { hours, minutes: Math.floor((seconds % 3600) / 60) })
}

function Row({ label, children }) {
  return <div className="u-detail"><span>{label}</span><b>{children}</b></div>
}

// The host is the layer that takes every line down at once and the one nothing else reports:
// the NIC shows no errors, the link stays up, and a brown-out only surfaces minutes later as
// unexplained packet loss. This is where that evidence lives.
function HostPanel({ host, alerts, loading, clearing, onClear, t }) {
  if (loading) return <Empty title={t('Reading host information…')} detail={t('Collecting power, storage, memory and network status.')} />
  if (!host?.model && !host?.memory) return <Empty title={t('Host information unavailable')} detail={t('The control plane has not sampled the host yet.')} />
  const mem = host.memory || {}, disk = host.disk || {}, load = host.load || {}, net = host.network || {}
  const throttle = host.throttling || {}
  const sticky = throttle.since_boot || [], now = throttle.now || []
  return <div className="u-device-grid">
    {!!alerts.length && <div className="card u-panel" style={{ gridColumn: '1 / -1' }}>
      <div className="u-card-head"><h3>{t('Needs attention')}</h3><button className="btn btn-ghost" disabled={clearing} onClick={onClear}>{t(clearing ? 'Clearing…' : 'Clear')}</button></div>
      {alerts.map(a => <p key={a.code} className={a.severity === 'critical' ? 'u-error' : 'u-note'} style={{ marginTop: 8 }}>
        {t(HOST_ALERT_TEXT[a.code] || a.code)}
        {a.detail?.events ? ' ' + t('({count} events, last {last})', { count: a.detail.events, last: a.detail.last || '—' }) : ''}
      </p>)}
    </div>}

    <div className="card u-panel">
      <h3>{t('Machine')}</h3>
      <Row label={t('CPU model')}>{host.model || '—'}</Row>
      <Row label={t('Uptime')}>{host.uptime_seconds ? formatDuration(host.uptime_seconds, t) : '—'}</Row>
      <Row label={t('Temperature')}>{host.temperature_c != null ? `${host.temperature_c} °C` : '—'}</Row>
      <Row label={t('CPU frequency')}>{host.cpu_mhz ? `${host.cpu_mhz} MHz` : '—'}</Row>
      <Row label={t('Load (1m / per core)')}>{load['1m'] != null ? `${load['1m']} / ${load.per_core} (${load.cores} ${t('cores')})` : '—'}</Row>
    </div>

    <div className="card u-panel">
      <h3>{t('Memory and storage')}</h3>
      <Row label={t('Memory')}>{mem.total_mb ? t('{used}% of {total} MB used', { used: mem.used_percent, total: mem.total_mb }) : '—'}</Row>
      <Row label={t('Swap')}>{mem.swap_total_mb ? t('{used} MB of {total} MB ({percent}%)', { used: mem.swap_used_mb, total: mem.swap_total_mb, percent: mem.swap_used_percent }) : '—'}</Row>
      <Row label={t('Disk')}>{disk.total_mb ? t('{used}% used · {free} MB free', { used: disk.used_percent, free: disk.free_mb }) : '—'}</Row>
    </div>

    <div className="card u-panel">
      <h3>{t('Network')}</h3>
      {(net.addresses || []).map(a => <Row key={`${a.interface}-${a.address}`} label={a.interface}>{a.address}</Row>)}
      {!net.addresses?.length && <Row label={t('Addresses')}>—</Row>}
      <Row label={t('Default route')}>{(net.default_interfaces || []).join(', ') || '—'}</Row>
      {net.usb_attached && <Row label={t('Uplink attachment')}>{t('USB — shares its bus and power with the modem and reader')}</Row>}
      {!!net.counters && <Row label={t('Interface errors / dropped')}>{`${(net.counters.rx_errors ?? 0) + (net.counters.tx_errors ?? 0)} / ${(net.counters.rx_dropped ?? 0) + (net.counters.tx_dropped ?? 0)}`}</Row>}
    </div>

    {(!!throttle.raw || !!host.undervoltage) && <div className="card u-panel">
      <h3>{t('Power and throttling')}</h3>
      <Row label={t('Right now')}>{now.length ? now.map(x => t(`throttle.${x}`)).join(', ') : t('Normal')}</Row>
      <Row label={t('Since boot')}>{sticky.length ? sticky.map(x => t(`throttle.${x}`)).join(', ') : t('Nothing recorded')}</Row>
      {!!host.undervoltage?.count && <Row label={t('Under-voltage events')}>{t('{count} · last {last}', { count: host.undervoltage.count, last: host.undervoltage.last || '—' })}</Row>}
      <p className="u-note">{t('Under-voltage is invisible everywhere else: the link stays up and the interface reports no errors, so it surfaces minutes later as packet loss on every line at once.')}</p>
    </div>}

    {!!host.usb_devices?.length && <div className="card u-panel">
      <h3>{t('USB devices')}</h3>
      {host.usb_devices.map((d, i) => <Row key={`${d}-${i}`} label={`#${i + 1}`}>{d}</Row>)}
    </div>}
  </div>
}

function AgentLocationDetails({ agent, language }) {
  const zh = language === 'zh'
  const meta = agent?.meta || {}
  const missing = zh ? '未上报' : 'Not reported'
  return <div style={{ overflowWrap: 'anywhere', minWidth: 0 }}>
    <div className="u-detail"><span>{zh ? '主机名' : 'Hostname'}</span><b>{meta.hostname || missing}</b></div>
    <div className="u-detail"><span>{zh ? '系统版本' : 'Operating system'}</span><b>{[meta.os_name, meta.os_version].filter(Boolean).join(' ') || missing}</b></div>
    <div className="u-detail"><span>{zh ? '内核版本' : 'Kernel'}</span><b>{meta.kernel_version || missing}</b></div>
    <div className="u-detail"><span>IP</span><b>{meta.addresses?.length ? meta.addresses.map(address => <div key={address}>{address}</div>) : missing}</b></div>
    <div className="u-detail"><span>Agent ID</span><b>{agent?.id || missing}</b></div>
    <div className="u-detail"><span>{zh ? 'Agent 版本' : 'Agent version'}</span><b>{meta.agent_version || missing}</b></div>
  </div>
}

function DiagnosticDeviceDetails({ device, language }) {
  const { t } = useI18n()
  return <div style={{ overflowWrap: 'anywhere', minWidth: 0 }}>
    <p>{deviceIdentityLine(device, t)}</p>
    <div className="u-detail"><span>{language === 'zh' ? '线路 ID' : 'Line ID'}</span><b>{device.instance_id || '—'}</b></div>
    <div className="u-detail"><span>ICCID</span><b title={device.sim?.iccid || ''}>{device.sim?.iccid ? formatMiddleEllipsis(device.sim.iccid) : '—'}</b></div>
    <div className="u-detail"><span>{language === 'zh' ? '设备路径' : 'Device path'}</span><b>{device.stable_path || '—'}</b></div>
  </div>
}

function agentsDigest(agents) {
  if (!Array.isArray(agents)) return ''
  return JSON.stringify(agents.map(a => ({
    id: a?.agent_id || a?.id || '',
    gen: a?.process_generation || '',
    conn: a?.connected_at || '',
    label: a?.label || '',
    region: a?.region || '',
    notes: a?.notes || '',
    caps: a?.capabilities || [],
    topo: a?.topology || null,
  })))
}

export function DiagnosticsPage(props) {
  const { t, language } = useI18n(); const [tab, setTab] = useState('health'); const [results, setResults] = useState({}); const { devices } = props
  const [system, setSystem] = useState(null)
  const [hostLoading, setHostLoading] = useState(true)
  const [clearingAlerts, setClearingAlerts] = useState(false)
  const [agents, setAgents] = useState([])
  const [agentsLoading, setAgentsLoading] = useState(false)
  const [agentsError, setAgentsError] = useState('')
  const [hostError, setHostError] = useState('')
  const agentReadBusy = useRef(false)
  const hostReadBusy = useRef(false)
  const mounted = useRef(true)
  useEffect(() => {mounted.current=true;return () => {mounted.current=false}},[])
  const loadAgents = useCallback(async () => {
    if(agentReadBusy.current)return
    agentReadBusy.current=true;setAgentsLoading(true)
    try {const value=await api.agentHealth();if(mounted.current){setAgents(value.agents || []);setAgentsError('')}}
    catch(error){if(mounted.current)setAgentsError(error.message)}
    finally{agentReadBusy.current=false;if(mounted.current)setAgentsLoading(false)}
  },[])
  const loadHost = useCallback(async () => {
    if(hostReadBusy.current)return
    hostReadBusy.current=true;setHostLoading(true)
    try {const value=await api.diagnosticSystemStatus();if(mounted.current){setSystem(value);props.setSystemMeta?.(prev=>({...prev,...value}));setHostError('')}}
    catch(error){if(mounted.current)setHostError(error.message)}
    finally{hostReadBusy.current=false;if(mounted.current)setHostLoading(false)}
  },[props.setSystemMeta])
  // The host is where an outage that hits every line at once comes from, so this refreshes
  // on its own rather than showing whatever was true when the page was opened.
  useEffect(() => {
    if (tab === 'advanced') return
    loadHost(); const timer = setInterval(loadHost, 30 * 1000); return () => clearInterval(timer)
  }, [loadHost,tab])
  useEffect(() => {
    if (tab !== 'health') return
    loadAgents()
    const fallback = setInterval(loadAgents, 60 * 1000)
    let lastDigest = null
    const unsubscribe = props.subscribe?.(message => {
      if (message.type !== 'go.snapshot' || !Array.isArray(message.snapshot?.agents)) return
      const digest = agentsDigest(message.snapshot.agents)
      if (lastDigest !== null && lastDigest !== digest) void loadAgents()
      lastDigest = digest
    })
    return () => { clearInterval(fallback); unsubscribe?.() }
  }, [props.subscribe,loadAgents,tab])
  const host = system?.host || {}
  const hostAlerts = system?.host_alerts || []
  const issueUrl = `${(system?.repository_url || 'https://github.com/lovitus/mdd-sim-gateway').replace(/\/$/, '')}/issues/new/choose`
  const clearHostAlerts = async () => { try { setClearingAlerts(true); const next = await api.clearHostAlerts(hostAlerts); setSystem(next); props.setSystemMeta?.(prev=>({...prev,...next})); props.showToast(t('Host alerts acknowledged')) } catch (e) { props.showToast(e.message) } finally { setClearingAlerts(false) } }
  const run = async d => { try { const result = await api.deviceDiagnostics(d.id); setResults(x => ({ ...x, [d.id]: result })); props.showToast(result.ok ? t('Diagnostics passed') : t('Diagnostics found problems')) } catch (e) { props.showToast(e.message) } }
  return <div className="u-page"><div className="u-tabs"><button className={tab === 'health' ? 'active' : ''} onClick={() => setTab('health')}>{t('Health')}</button><button className={tab === 'agents' ? 'active' : ''} onClick={() => setTab('agents')}>{language === 'zh' ? 'Agent 主机' : 'Agent hosts'}</button><button className={tab === 'host' ? 'active' : ''} onClick={() => setTab('host')}>{language === 'zh' ? '网关主机' : 'Gateway host'}{!!hostAlerts.length && <i className={`u-nav-dot ${hostAlerts.some(a => a.severity === 'critical') ? 'critical' : 'warning'}`} />}</button><button className={tab === 'logs' ? 'active' : ''} onClick={() => setTab('logs')}>{t('Live logs')}</button><button className={tab === 'bundle' ? 'active' : ''} onClick={() => setTab('bundle')}>{t('Support bundle')}</button><button className={tab==='advanced'?'active':''} onClick={()=>setTab('advanced')}>{language==='zh'?'高级诊断':'Advanced diagnostics'}</button></div>
    {tab === 'advanced' && <AdvancedDiagnostics {...props} />}
    {tab === 'health' && <><div style={{display:'flex',gap:8,alignItems:'center'}}><button className="btn btn-ghost" disabled={agentsLoading} onClick={loadAgents}>{t('Refresh')}</button>{agentsError && <span role="alert" className="u-error">{agentsError}</span>}</div><div className="u-device-grid">{devices.map((d, i) => <div className="card u-panel" key={d.id}>
      <h3>{deviceTitle(d, i)}</h3><DiagnosticDeviceDetails device={d} language={language} />
      <AgentLocationDetails agent={agents.find(agent => agent.id === d.agent_id)} language={language} />
      <div className="u-detail"><span>{t('4G network')}</span><Badge state={capability(d, 'connection').actual} /></div><div className="u-detail"><span>VoWiFi / IMS</span><Badge state={capability(d, 'vowifi').actual} /></div><button className="btn btn-ghost" onClick={() => run(d)}>{t('Run diagnostics')}</button>{results[d.id]?.checks?.map(check => <div className="u-detail" key={check.name}><span>{check.name}</span><b>{check.ok ? '✓' : '✕'} {check.detail}</b></div>)}</div>)}</div></>}
    {tab === 'agents' && <AgentFleetPanel devices={devices} subscribe={props.subscribe} showToast={props.showToast} onSummaryChange={summary => props.setSystemMeta?.(s => ({ ...s, fleet_summary: summary }))} onSelectDevice={id => { props.setSelectedDeviceId?.(id); props.setView?.('devices') }} />}
    {tab === 'host' && <><button className="btn btn-ghost" disabled={hostLoading} onClick={loadHost}>{t('Refresh')}</button>{hostError && <p role="alert" className="u-error">{hostError}</p>}{(!hostError || system) && <HostPanel host={host} alerts={hostAlerts} loading={hostLoading && !system} clearing={clearingAlerts} onClear={clearHostAlerts} t={t} />}</>}
    {tab === 'logs' && <Logs {...props} />}
    {tab === 'bundle' && <div className="card u-panel"><h2>{t('Redacted support bundle')}</h2><p>{t('Contains status, configuration shape and bounded logs. SIM identities, phone numbers, credentials and cryptographic material are removed.')}</p><div className="u-support-actions"><a className="btn btn-primary" href={api.supportBundleUrl}>{t('Download support bundle')}</a><div><b>{t('Found a problem or have a suggestion?')}</b><p>{t('Open a GitHub Issue. For faults, attach the redacted support bundle when appropriate.')}</p><a href={issueUrl} target="_blank" rel="noreferrer">{t('Submit an Issue')} ↗</a></div></div></div>}
  </div>
}
