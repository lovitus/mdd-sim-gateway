import React, { useEffect, useMemo, useRef, useState } from 'react'
import { api } from '../api.js'
import { isHostOnlyLine } from '../../goV1Adapter.js'
import { useI18n } from '../i18n.jsx'
import DonorBudget from './DonorBudget.jsx'
import { simHomeCountry } from '../../simCountry.js'
import { networkProbeError } from '../networkAdapter.js'
import RichSelect from './RichSelect.jsx'
import { Badge, Empty, ProxyNodeName, exitChangeReason } from './DeviceControlViews.jsx'

export function CountryExitControl({ device, refresh, showToast, onConfigure }) {

  const { t, language } = useI18n()
  const [saving, setSaving] = useState(false)
  const busy = useRef(false)
  if (isHostOnlyLine(device)) {
    return <div className="u-note" role="status" style={{ marginBottom: 16 }}>
      {t('This line is managed exclusively by its hosting Agent (host_only). Proxy exit settings are configured on the hosting Agent.')}
    </div>
  }
  const route = device.egress || {}
  const home = simHomeCountry(device.sim?.mcc)
  const countries = [...new Set([...COUNTRY_CODES, ...(route.available_countries || []), home, route.country].filter(Boolean))]
    .sort((a, b) => countryLabel(a, language).localeCompare(countryLabel(b, language)))
  const select = async (country) => {
    if (!device.instance_id || !country || busy.current) return
    busy.current = true
    setSaving(true)
    try {
      await api.setLineCountry(device.instance_id, country, device.sim?.iccid)
      await refresh()
      showToast(t('Country saved. Apply the saved configuration in the SIM tab.'))
    } catch (error) { showToast(`${t('Error')}: ${error.message}`) }
    finally { busy.current = false; setSaving(false) }
  }
  return <div className="u-note" style={{ marginBottom: 16 }}>
    <label>{t('Country exit selection')}</label>
    <RichSelect
      ariaLabel={t('Country exit selection')}
      value={route.override || ''}
      disabled={saving || !device.instance_id}
      placeholder={t('Choose an exit country')}
      options={countries.map(country => ({
        value: country,
        title: countryLabel(country, language),
        status: (route.available_countries || []).includes(country) ? t('Configured') : '',
        statusTone: (route.available_countries || []).includes(country) ? 'ready' : undefined,
        keywords: [country, ...countryKeywords(country)],
      }))}
      onChange={val => select(val)}
    />
    <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginTop: 8 }}>
      {home && <button className="btn btn-ghost" disabled={saving || !device.instance_id} onClick={() => select(home)}>{t('Use SIM home country')} ({home.toUpperCase()})</button>}
      <button className="btn btn-ghost" onClick={onConfigure}>{t(device.instance_id ? 'Open SIM configuration' : 'Configure SIM')}</button>
    </div>
    <div style={{ fontSize: 12, color: 'var(--text-mute)', marginTop: 6 }}>
      {device.instance_id
        ? t('Saved configuration and the active route can differ until protected apply succeeds.')
        : t('Line not configured')}
    </div>
  </div>
}

const COUNTRY_CODES = `ad ae af ag ai al am ao ar at au az ba bb bd be bf bg bh bi bj bn bo br bs bt bw by bz ca cd cf cg ch ci ck cl cm cn co cr cu cv cy cz de dj dk dm do dz ec ee eg er es et fi fj fm fr ga gb gd ge gh gm gn gq gr gt gw gy hk hn hr ht hu id ie in iq ir is it jm jo jp ke kg kh ki km kn kp kr kw ky kz la lb lc li lk lr ls lt lu lv ly ma mc md me mg mk ml mm mn mo mr mt mu mv mw mx my mz na ne ng ni nl no np nz om pa pe pg ph pk pl pr ps pt pw py qa ro rs ru rw sa sb sc sd se sg si sk sl sm sn so sr ss st sv sy sz td tg th tm tn to tr tt tv tw tz ua ug us uy uz vc ve vg vi vn vu ws ye za zm zw`.split(' ')

function countryLabel(code, language) {
  try { return `${new Intl.DisplayNames([language === 'zh' ? 'zh-CN' : 'en'], { type: 'region' }).of(code.toUpperCase())} (${code.toUpperCase()})` }
  catch { return code.toUpperCase() }
}

export function countryName(code, language) {
  try { return new Intl.DisplayNames([language === 'zh' ? 'zh-CN' : 'en'], { type: 'region' }).of(code.toUpperCase()) }
  catch { return code.toUpperCase() }
}

function countryKeywords(code) {
  const values = [code.toUpperCase()]
  for (const locale of [navigator.language || 'zh-CN', 'en']) {
    try { values.push(new Intl.DisplayNames([locale], { type: 'region' }).of(code.toUpperCase())) } catch { /* ISO code remains */ }
  }
  return [...new Set(values.filter(Boolean))]
}

function EyeIcon({ open }) {
  return <svg className="u-eye-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="M2.4 12s3.5-6 9.6-6 9.6 6 9.6 6-3.5 6-9.6 6-9.6-6-9.6-6Z"/><circle cx="12" cy="12" r="2.7"/>{!open && <path d="M4 4 20 20"/>}</svg>
}

function buildModemSimOption(modem, t) {
  const title = modem.line_name || modem.device_name || t('Data SIM')
  const carrierPart = [modem.carrier, modem.country ? String(modem.country).toUpperCase() : ''].filter(Boolean).join(' · ')
  return {
    value: modem.iccid,
    title,
    phone: modem.phone || '',
    iccid: modem.iccid,
    status: modem.online ? (modem.allowed ? t('Online') : t('Borrow disabled')) : t('Offline'),
    statusTone: modem.online ? (modem.allowed ? 'ready' : 'warning') : 'offline',
    badges: [
      carrierPart,
      modem.data_state ? `4G: ${modem.data_state}` : '',
      modem.agent_label || modem.agent_id || '',
    ].filter(Boolean),
    keywords: [title, modem.phone, modem.iccid, modem.carrier, modem.country, modem.agent_label, modem.agent_id, modem.device_name].filter(Boolean),
  }
}

export function EgressPage({ showToast, instances = [] }) {
  const { t, language } = useI18n()
  const hostOnlyIccids = useMemo(() => new Set(
    (instances || [])
      .filter(inst => isHostOnlyLine(inst))
      .map(inst => String(inst.iccid || inst.card_id || '').trim())
      .filter(Boolean),
  ), [instances])
  const [s, setS] = useState(null)
  const [live, setLive] = useState(null)
  const [newCountry, setNewCountry] = useState('')
  const [profileDraft, setProfileDraft] = useState(null)
  const [revealSensitive, setRevealSensitive] = useState(false)
  const [saving, setSaving] = useState(false)
  const [profileTests, setProfileTests] = useState({})
  const [exitTests, setExitTests] = useState({})
  const profileTestBusy = useRef(new Set())
  const networkOperationBusy = useRef(false)
  const [remoteModems, setRemoteModems] = useState([])
  const [liveError, setLiveError] = useState('')
  const [simError, setSimError] = useState('')
  const [settingsError, setSettingsError] = useState('')
  const retrySettings = () => {
    setSettingsError('')
    api.networkSettings().then(setS).catch(error => setSettingsError(error.message))
  }
  useEffect(() => {
    let stopped = false, timer, step = 0
    const deadline = Date.now() + 600000
    api.networkSettings().then(value => {if (!stopped) setS(value)}).catch(error => {if (!stopped) setSettingsError(error.message)})
    api.cellularSims().then(result => {if (!stopped) setRemoteModems(result.sims || [])}).catch(error => {if (!stopped) setSimError(error.message)})
    const observe = async () => {
      try {const value = await api.egressStatus(); if (!stopped) {setLive(value);setLiveError('')}}
      catch (error) {if (!stopped) setLiveError(error.message);if (error.status === 401) return}
      const delay = [30000,60000,120000,180000,240000][Math.min(step++,4)]
      if (!stopped && Date.now() + delay < deadline) timer = setTimeout(observe,delay)
    }
    observe()
    return () => {stopped = true;clearTimeout(timer)}
  }, [])
  useEffect(() => {
    if (!profileDraft) return undefined
    const closeOnEscape = event => { if (event.key === 'Escape') setProfileDraft(null) }
    window.addEventListener('keydown', closeOnEscape)
    return () => window.removeEventListener('keydown', closeOnEscape)
  }, [profileDraft])
  const selectableModems = useMemo(
    () => (remoteModems || []).filter(modem => !hostOnlyIccids.has(String(modem?.iccid || '').trim())),
    [remoteModems, hostOnlyIccids],
  )
  if (!s) return settingsError ? <div role="alert" className="u-error">{settingsError}<button className="btn btn-ghost" onClick={retrySettings}>{t('Retry')}</button></div> : <p>{t('Loading')}…</p>
  const proxy = s.proxy || { profiles: {}, exits: {} }
  const patch = p => setS(x => ({ ...x, proxy: { ...x.proxy, ...p } }))
  const profiles = proxy.profiles || {}
  const profileTypeLabel = profile => profile.type === 'subscription' ? t('Subscription link') : profile.type === 'node' ? t('Individual node') : profile.type === 'existing' ? t('Imported outbound') : profile.type === 'cellular_sim' ? t('Data SIM') : 'SOCKS5'
  const patchExit = (country, p) => patch({ exits: { ...(proxy.exits || {}), [country]: { ...(proxy.exits?.[country] || {}), ...p } } })
  const patchProfile = (id, p) => patch({ profiles: { ...profiles, [id]: { ...profiles[id], ...p } } })
  const removeExit = country => { const exits = { ...(proxy.exits || {}) }; delete exits[country]; patch({ exits }) }
  const openAddProfile = () => setProfileDraft({ type: 'subscription', name: '', url: '', refresh_minutes: 30, value: '', server: '', port: 1080, username: '', password: '', iccid: '' })
  const confirmAddProfile = () => {
    if (!profileDraft) return
    if (profileDraft.type === 'cellular_sim' && hostOnlyIccids.has(String(profileDraft.iccid || '').trim())) {
      showToast?.(t('This SIM is managed exclusively by its hosting Agent (host_only) and cannot be used as a Core data exit.'))
      return
    }
    const id = `proxy-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 7)}`
    const name = profileDraft.name.trim() || t(profileDraft.type === 'subscription' ? 'New subscription' : profileDraft.type === 'node' ? 'New node' : profileDraft.type === 'cellular_sim' ? 'Data SIM' : 'New SOCKS5 proxy')
    const detail = profileDraft.type === 'subscription'
      ? { url: profileDraft.url.trim(), refresh_minutes: profileDraft.refresh_minutes || 30 }
      : profileDraft.type === 'node'
        ? { value: profileDraft.value.trim() }
        : profileDraft.type === 'existing'
          ? { outbound_tag: (profileDraft.outbound_tag || '').trim() }
        : profileDraft.type === 'cellular_sim'
          ? { sim_iccid: profileDraft.iccid }
          : { server: profileDraft.server.trim(), port: profileDraft.port || 1080, username: profileDraft.username, password: profileDraft.password }
    patch({ profiles: { ...profiles, [id]: { name, type: profileDraft.type, ...detail } } })
    setProfileDraft(null)
  }
  const draftReady = !!profileDraft && (profileDraft.type === 'subscription' ? !!profileDraft.url.trim() : profileDraft.type === 'node' ? !!profileDraft.value.trim() : profileDraft.type === 'existing' ? !!(profileDraft.outbound_tag || '').trim() : profileDraft.type === 'cellular_sim' ? (/^\d{18,22}$/.test(profileDraft.iccid) && !hostOnlyIccids.has(String(profileDraft.iccid || '').trim())) : !!profileDraft.server.trim() && +profileDraft.port > 0 && +profileDraft.port <= 65535)
  const removeProfile = id => {
    const countries = Object.entries(proxy.exits || {}).filter(([, ex]) => ex.profile_id === id).map(([country]) => country.toUpperCase())
    if (countries.length) { showToast(t('This proxy is used by: {countries}', { countries: countries.join(', ') })); return }
    const next = { ...profiles }; delete next[id]
    setS(current => ({ ...current, proxy: { ...current.proxy, profiles: next },
      updates: current.updates?.proxy_profile_id === id
        ? { proxy_mode: 'auto', proxy_profile_id: '' } : current.updates }))
  }
  const testProfile = async (id, checkPublicIP = false) => {
    if (networkOperationBusy.current || profileTestBusy.current.has(id)) return
    networkOperationBusy.current = true; setSaving(true)
    profileTestBusy.current.add(id)
    setProfileTests(x => ({ ...x, [id]: { busy: true } }))
    try {
      const result = checkPublicIP
        ? await api.testProxyProfile(id, profiles[id], true)
        : await api.testProxyProfile(id, profiles[id])
      setProfileTests(x => ({
        ...x,
        [id]: {
          ok: true,
          latency: result.latency_ms,
          target: result.target,
          publicIP: result.public_ip || null,
          publicIPError: result.public_ip_error || '',
        },
      }))
      showToast(t(profiles[id].type === 'cellular_sim' ? 'Borrowed data UDP test passed ({latency} ms via {target})' : 'Node UDP test passed ({latency} ms via {target})', {
        latency: result.latency_ms, target: result.target || '—' }))
    } catch (error) {
      const translated = networkProbeError(error,t)
      const safeProbeDetail = /^(UDP probes (failed|timed out):|UDP test failed:|SOCKS5 proxy returned an invalid UDP response|UDP DNS response did not match)/.test(error.message)
      const message = profiles[id].type === 'cellular_sim' || translated !== error.message || safeProbeDetail
        ? translated
        : t('UDP test failed. Check the proxy address, credentials, protocol and UDP support.')
      setProfileTests(x => ({ ...x, [id]: { ok: false, error: message } }))
      showToast(message)
    } finally { profileTestBusy.current.delete(id); networkOperationBusy.current = false; setSaving(false) }
  }
  const addExit = () => { if (!newCountry) return; patchExit(newCountry, { enabled: true, profile_id: '', keywords: countryKeywords(newCountry) }); setNewCountry('') }
  const available = COUNTRY_CODES.filter(code => !proxy.exits?.[code]).sort((a, b) => countryLabel(a, language).localeCompare(countryLabel(b, language)))
  const save = async () => {
    if (networkOperationBusy.current) return
    networkOperationBusy.current = true; setSaving(true)
    let stage = 'save'
    try {
      const saved = await api.saveNetworkSettings(s)
      setS(saved); stage = 'apply'
      const applied = await api.refreshEgress(saved.__revision)
      stage = 'readback'
      setLive(await api.egressStatus()); setLiveError('')
      showToast(applied.state === 'partial' ? t('Healthy exits applied. Unavailable countries: {countries}', {countries:(applied.failed_countries || []).map(country => country.toUpperCase()).join(', ')}) : t('Saved and applied'))
    } catch (error) {
      if (stage === 'readback') setLiveError(error.message)
      const detail = error.code && error.code !== error.message ? `${t(error.code)}: ${error.message}` : t(error.message)
      showToast(`${t(stage === 'save' ? 'Configuration save failed' : stage === 'apply' ? 'Configuration saved; application failed or is unconfirmed' : 'Configuration applied; status readback failed')}: ${detail}`)
    } finally {networkOperationBusy.current = false; setSaving(false)}
  }
  const testAppliedExit = async (country, checkPublicIP = false) => {
    if (networkOperationBusy.current) return
    networkOperationBusy.current = true; setSaving(true)
    setExitTests(x => ({ ...x, [country]: { busy: true } }))
    try {
      const result = checkPublicIP ? await api.testEgress(country, true) : await api.testEgress(country)
      setExitTests(x => ({
        ...x,
        [country]: {
          ok: true,
          latency: result.latency_ms,
          target: result.target,
          publicIP: result.public_ip || null,
          publicIPError: result.public_ip_error || '',
        },
      }))
      showToast(t('Applied exit UDP DNS probe passed ({latency} ms via {target})', {latency:result.latency_ms,target:result.target || '—'}))
    } catch (error) {
      setExitTests(x => ({ ...x, [country]: { ok: false, error: error.message } }))
      showToast(error.message)
    }
    finally {networkOperationBusy.current = false; setSaving(false)}
  }
  return <div className="u-page">
    {liveError && <p role="alert" className="u-error">{t('Exit status read failed; previous observation is stale')}: {liveError}</p>}
    {simError && <p role="alert" className="u-error">{t('SIM inventory read failed; saved bindings are preserved')}: {simError}</p>}
    {live?.error && <p role="alert" className="u-error">{t(live.error)}</p>}
    <fieldset disabled={saving} style={{display:'contents'}}>
    <div className="card u-panel u-routing-policy"><div className="u-card-head"><div><h2>{t('Country proxy routing')}</h2><p>{t('When enabled, VoWiFi uses the proxy assigned to its SIM country and never falls back to the default network if that exit fails.')}</p></div><div className="u-head-actions"><Badge state={proxy.enabled && live ? 'on' : 'off'}>{proxy.enabled ? (live ? t('Enabled') : t('Status unavailable')) : t('Disabled')}</Badge><label className="u-title-toggle"><span>{t('Enable country proxy exits')}</span><input type="checkbox" className="u-toggle" checked={!!proxy.enabled} onChange={e => patch({ enabled: e.target.checked })} /></label></div></div><p className="u-routing-impact">{proxy.enabled ? t('On: each line uses its country exit. If the proxy or UDP validation fails, only that line’s VoWiFi stops; it will not leak through the host’s default network.') : t('Off: country exits are bypassed and VoWiFi uses the host’s default network. Country assignments and proxy settings are kept for later.')}</p>{Object.values(profiles).some(profile => profile.type === 'existing') && <><label>{t('Existing sing-box config')}</label><input className="mono" value={proxy.existing_singbox_config || ''} onChange={e => patch({ existing_singbox_config: e.target.value })} placeholder="/etc/sing-box/config.json" /></>}</div>
    <div className="u-section-title u-proxy-library-head"><div><h2>{t('Proxy library')}</h2><p>{t('Add reusable subscriptions, individual nodes, or SOCKS5 proxies, then assign them to country exits below.')}</p></div><div className="u-proxy-toolbar"><button className="u-icon-button" type="button" aria-pressed={revealSensitive} onClick={() => setRevealSensitive(x => !x)} title={t(revealSensitive ? 'Hide sensitive information' : 'Show sensitive information')}><EyeIcon open={revealSensitive}/><span>{t('Sensitive information')}</span></button><button className="btn btn-primary" onClick={openAddProfile}>{t('+ Add proxy')}</button></div></div>
    {!Object.keys(profiles).length ? <Empty title={t('No proxies configured')} detail={t('Add a subscription, individual node, or SOCKS5 proxy above.')} /> : <div className="u-proxy-list">{Object.entries(profiles).map(([id, profile]) => {
      const usedBy = Object.entries(proxy.exits || {}).filter(([, ex]) => ex.profile_id === id).map(([country]) => countryLabel(country, language))
      return <div className="card u-proxy-row" key={id}>
        <div className="u-proxy-identity"><span className="u-proxy-kind">{profileTypeLabel(profile)}</span><input aria-label={t('Name')} value={profile.name || ''} onChange={e => patchProfile(id, { name: e.target.value })} />{usedBy.length ? <small>{t('Used by {countries}', { countries: usedBy.join(', ') })}</small> : <small>{t('Not assigned to a country exit')}</small>}</div>
        <div className="u-proxy-primary">
          {profile.type === 'subscription' && <><label>{t('Subscription URL')}</label><input className="mono" type={revealSensitive ? 'text' : 'password'} autoComplete="off" value={profile.url || ''} onChange={e => patchProfile(id, { url: e.target.value })} placeholder="https://…" /></>}
          {profile.type === 'node' && <><label>{t('Node chain (one hop per line)')}</label><textarea className={`mono ${!revealSensitive && profile.value ? 'u-secret-text' : ''}`} rows="3" spellCheck="false" autoComplete="off" value={profile.value || ''} onChange={e => patchProfile(id, { value: e.target.value })} placeholder={t('vless://first-hop…\nsocks5://final-exit…')} /><small>{t('Enter hops in traffic order. The first line is reached first; the last line is the public exit.')}</small></>}
          {profile.type === 'socks5' && <><label>{t('Server')}</label><input className="mono" type={revealSensitive ? 'text' : 'password'} value={profile.server || ''} onChange={e => patchProfile(id, { server: e.target.value })} /></>}
          {profile.type === 'cellular_sim' && <><label>SIM</label><RichSelect
            ariaLabel="SIM"
            value={profile.sim_iccid || ''}
            placeholder={t('Select a SIM…')}
            options={[
              { value: '', title: t('Select a SIM…') },
              ...(profile.sim_iccid && !selectableModems.some(modem => modem.iccid === profile.sim_iccid)
                ? [{
                  value: profile.sim_iccid,
                  title: hostOnlyIccids.has(String(profile.sim_iccid).trim())
                    ? t('Host-only SIM (cannot be managed by Core)')
                    : t('Saved SIM (not in current inventory)'),
                  iccid: profile.sim_iccid,
                  status: hostOnlyIccids.has(String(profile.sim_iccid).trim()) ? t('Host-only') : t('Offline'),
                  statusTone: 'warning',
                  disabled: hostOnlyIccids.has(String(profile.sim_iccid).trim()),
                  keywords: [profile.sim_iccid, t('Saved SIM (not in current inventory)')],
                }]
                : []),
              ...selectableModems.map(modem => buildModemSimOption(modem, t)),
            ]}
            onChange={val => patchProfile(id, { sim_iccid: val })}
          /></>}
          {profile.type === 'existing' && <><label>{t('Existing outbound tag')}</label><input value={profile.outbound_tag || ''} onChange={e => patchProfile(id, { outbound_tag: e.target.value })} /></>}
        </div>
        <div className="u-proxy-secondary">
          {profile.type === 'subscription' && <><label>{t('Refresh interval')}</label><div className="u-number-suffix"><input type="number" min="1" value={profile.refresh_minutes || 30} onChange={e => patchProfile(id, { refresh_minutes: +e.target.value })} /><span>{t('minutes')}</span></div></>}
          {profile.type === 'node' && <small>{t('Up to 4 UDP-capable hops; a single line keeps the existing behavior.')}</small>}
          {profile.type === 'socks5' && <><label>{t('Port')}</label><input type="number" min="1" max="65535" value={profile.port || 1080} onChange={e => patchProfile(id, { port: +e.target.value })} /></>}
          {profile.type === 'existing' && <small>{t('Compatibility entry')}</small>}
          {profile.type === 'cellular_sim' && <small>{t('The binding follows the ICCID when the SIM moves to another modem or agent.')}</small>}
        </div>
        {profile.type === 'socks5' && <div className="u-proxy-auth"><div><label>{t('Username')}</label><input type={revealSensitive ? 'text' : 'password'} autoComplete="off" value={profile.username || ''} onChange={e => patchProfile(id, { username: e.target.value })} /></div><div><label>{t('Password')}</label><input type={revealSensitive ? 'text' : 'password'} autoComplete="new-password" value={profile.password || ''} onChange={e => patchProfile(id, { password: e.target.value })} /></div></div>}
        <div className="u-proxy-actions">{['node', 'socks5', 'cellular_sim'].includes(profile.type) && <><button className="btn btn-ghost" disabled={profileTests[id]?.busy} onClick={() => testProfile(id)}>{t(profileTests[id]?.busy ? 'Testing…' : profile.type === 'cellular_sim' ? 'Test borrowed data' : 'Test node UDP')}</button>{['node', 'socks5'].includes(profile.type) && <button className="btn btn-ghost" disabled={profileTests[id]?.busy} onClick={() => testProfile(id, true)}>{t('Check exit IP')}</button>}{profileTests[id]?.ok && <small className="u-test-ok">{t('Passed')} · {profileTests[id].latency} ms{profileTests[id].publicIP ? ` · ${profileTests[id].publicIP.ip}${profileTests[id].publicIP.country_code ? ` (${profileTests[id].publicIP.country_code})` : ''}` : ''}</small>}{profileTests[id]?.publicIPError && <small className="u-test-error">{profileTests[id].publicIPError}</small>}{profileTests[id] && !profileTests[id].busy && !profileTests[id].ok && <small className="u-test-error" title={profileTests[id].error}>{profileTests[id].error || t('Failed')}</small>}</>}<button className="btn btn-ghost u-proxy-remove" onClick={() => removeProfile(id)}>{t('Remove')}</button></div>
        {profile.type === 'cellular_sim' && profile.sim_iccid && <DonorBudget key={profile.sim_iccid} card={profile.sim_iccid} lineID={remoteModems.find(modem => modem.iccid === profile.sim_iccid)?.line_id} showToast={showToast}/>}
      </div>
    })}</div>}
    <div className="u-section-title"><div><h2>{t('Country exits')}</h2><p>{t('If no healthy UDP exit exists, only that SIM’s VoWiFi stops; 4G remains available.')}</p></div><div className="u-inline u-add-exit"><RichSelect
      ariaLabel={t('Country exits')}
      value={newCountry}
      placeholder={t('Select a country/region…')}
      options={[
        { value: '', title: t('Select a country/region…') },
        ...available.map(code => ({
          value: code,
          title: countryLabel(code, language),
          keywords: [code, ...countryKeywords(code)],
        })),
      ]}
      onChange={val => setNewCountry(val)}
      style={{ flex: 1, minWidth: 240 }}
    /><button className="btn btn-primary" disabled={!newCountry} onClick={addExit}>{t('+ Add')}</button></div></div>
    {!Object.keys(proxy.exits || {}).length ? <Empty title={t('No country exits configured')} detail={t('Choose a country above, then configure its node source and keywords.')} /> : <div className="u-device-grid">{Object.entries(proxy.exits).map(([country, ex]) => {
      const st = liveError ? null : live?.exits?.[country]
      const selected = profiles[ex.profile_id]
      const subscription = selected?.type === 'subscription'
      return <div className="card u-panel" key={country}><div className="u-card-head"><h3>{countryLabel(country, language)}</h3><div className="u-head-actions"><Badge state={st?.ready ? 'on' : st ? 'error' : 'off'}>{st?.ready ? t('Exit running') : t('Not connected')}</Badge><label className="u-title-toggle"><span>{t('Enabled')}</span><input type="checkbox" className="u-toggle" checked={ex.enabled !== false} onChange={e => patchExit(country, { enabled: e.target.checked })} /></label></div></div>
        <label>{t('Exit proxy')}</label><RichSelect
          ariaLabel={`${countryLabel(country, language)} ${t('Exit proxy')}`}
          value={ex.mode === 'direct' ? '__direct' : ex.profile_id || ''}
          placeholder={t('Select a proxy…')}
          options={[
            { value: '', title: t('Select a proxy…') },
            ...Object.entries(profiles).map(([id, item]) => ({
              value: id,
              title: item.name || t('Unnamed proxy'),
              badges: [profileTypeLabel(item)],
              iccid: item.type === 'cellular_sim' ? (item.sim_iccid || '') : '',
              keywords: [item.name, profileTypeLabel(item), item.sim_iccid].filter(Boolean),
            })),
            { value: '__direct', title: t('Explicit direct connection'), badges: ['Direct'] },
          ]}
          onChange={val => patchExit(country, val === '__direct' ? { mode: 'direct', profile_id: '' } : { mode: '', profile_id: val })}
        />
        {subscription && <><label>{t('Node-name keywords (comma-separated)')}</label><input value={(ex.keywords || []).join(', ')} onChange={e => patchExit(country, { keywords: e.target.value.split(',').map(x => x.trim()).filter(Boolean) })} /></>}
        {subscription
          ? <><label>{t('Current node')}</label>
            {/* The pinned name is kept in the list even when the live status is missing, so
                opening this page before the orchestrator answers cannot silently drop it. */}
            <RichSelect
              className="u-proxy-node-select"
              ariaLabel={`${countryLabel(country, language)} ${t('Current node')}`}
              value={ex.pinned_node || ''}
              options={[
                {
                  value: '',
                  title: st?.node ? t('Automatic — changes only when a line fails ({node})', { node: st.node }) : t('Automatic'),
                  renderTitle: <ProxyNodeName text={st?.node ? t('Automatic — changes only when a line fails ({node})', { node: st.node }) : t('Automatic')} />,
                },
                ...[...new Set([...(st?.candidates || []), ...(ex.pinned_node ? [ex.pinned_node] : [])])].map(name => ({
                  value: name,
                  title: name,
                  renderTitle: <ProxyNodeName text={name} />,
                  status: st?.node === name ? t('Active') : '',
                  statusTone: st?.node === name ? 'ready' : undefined,
                })),
              ]}
              onChange={val => patchExit(country, { pinned_node: val })}
            />
            {st?.pinned_missing && <p className="u-error u-proxy-node-text"><ProxyNodeName text={t('Pinned node “{node}” is no longer offered by the subscription; automatic selection is in use.', { node: ex.pinned_node })} /></p>}
            {/* Without this the picker shows the chosen node while the exit quietly runs on
                another one, which reads as "my setting did nothing". */}
            {!!ex.pinned_node && !!st?.node && st.node !== ex.pinned_node && !st?.pinned_missing
              && ((ex.pin_mode || 'lock') === 'lock'
                ? <p className="u-error u-proxy-node-text"><ProxyNodeName text={t('Not in use: the exit is running on “{node}”. Check whether the locked node is reachable.', { node: st.node })} /></p>
                : <p className="u-note u-proxy-node-text"><ProxyNodeName text={`${t('The preferred node is not in use; the exit is running on “{node}”. It returns to your preferred node the next time the exit has to change.', { node: st.node })} ${exitChangeReason(st, t, language)}`} /></p>)}
            {!!ex.pinned_node && <><label>{t('If that node stops working')}</label>
              <select value={ex.pin_mode || 'lock'} onChange={e => patchExit(country, { pin_mode: e.target.value })}>
                <option value="lock">{t('Keep using it — never switch automatically')}</option>
                <option value="prefer">{t('Move to another node, and come back to this one later')}</option>
              </select>
              <p className="u-note">{(ex.pin_mode || 'lock') === 'lock'
                ? t('Locked: the line stays down until you change this. Use it for a controlled comparison.')
                : t('Preferred: a failing line moves to another node, and returns to this one the next time the exit has to change anyway.')}</p></>}</>
          : <div className="u-detail"><span>{t('Current node')}</span><b className="u-proxy-node-text"><ProxyNodeName text={st?.node || '—'} /></b></div>}
        {st?.error && <p className="u-error">{st.error}</p>}
        {exitTests[country]?.publicIP && <p className="u-note mono">{t('Exit public IP')}: {exitTests[country].publicIP.ip}{exitTests[country].publicIP.country_code ? ` (${exitTests[country].publicIP.country_code})` : ''}{exitTests[country].publicIP.city ? ` · ${exitTests[country].publicIP.city}` : ''}</p>}
        {exitTests[country]?.publicIPError && <p className="u-error">{exitTests[country].publicIPError}</p>}
        <div className="u-inline"><button className="btn btn-ghost" onClick={() => testAppliedExit(country)}>{t('Test applied exit')}</button><button className="btn btn-ghost" onClick={() => testAppliedExit(country, true)}>{t('Check exit IP')}</button><button className="btn btn-ghost" onClick={() => removeExit(country)}>{t('Remove')}</button></div>
      </div>
    })}</div>}
    <button className="btn btn-primary" disabled={saving} onClick={save}>{t('Save and apply')}</button>
    {profileDraft && <div className="u-modal-backdrop" onClick={() => setProfileDraft(null)}>
      <div className="card u-proxy-modal" role="dialog" aria-modal="true" aria-labelledby="add-proxy-title" onClick={e => e.stopPropagation()}>
        <div className="u-proxy-modal-head"><div><h2 id="add-proxy-title">{t('Add proxy')}</h2><p>{t('Choose a source type. You can change the details before adding it to the library.')}</p></div><button className="u-modal-close" type="button" onClick={() => setProfileDraft(null)} aria-label={t('Cancel')}>×</button></div>
        <div className="u-proxy-type-grid">
          {[
            ['subscription', t('Subscription link'), t('Paste a Clash subscription URL. The gateway fetches it automatically, extracts compatible nodes, and refreshes it on schedule.'), '📡'],
            ['node', t('Individual node'), t('Paste one or more share links, one hop per line. The last line is the public exit.'), '🔗'],
            ['socks5', 'SOCKS5', t('Connect to a SOCKS5 server directly. It must support UDP ASSOCIATE for VoWiFi.'), '🧦'],
            ['existing', t('Imported outbound'), t('Use a UDP-capable outbound from an existing server-side sing-box configuration.'), '📄'],
            ['cellular_sim', t('Data SIM'), t('Borrow mobile data from an online remote modem. The mapping follows ICCID.'), '📶'],
          ].map(([type, title, detail, icon]) => <button type="button" key={type} className={`u-proxy-type ${profileDraft.type === type ? 'active' : ''}`} onClick={() => setProfileDraft({ ...profileDraft, type })}><span className="u-proxy-type-icon" aria-hidden="true">{icon}</span><b>{title}</b><small>{detail}</small></button>)}
        </div>
        <div className="u-proxy-modal-form">
          {profileDraft.type === 'existing' && <><label>{t('Existing outbound tag')}</label><input value={profileDraft.outbound_tag || ''} onChange={event => setProfileDraft({...profileDraft,outbound_tag:event.target.value})}/><p className="u-note">{t('Set the existing configuration path in the routing section before saving and applying.')}</p></>}
          <label>{t('Name')} <span>{t('optional')}</span></label><input autoFocus value={profileDraft.name} onChange={e => setProfileDraft({ ...profileDraft, name: e.target.value })} placeholder={t(profileDraft.type === 'subscription' ? 'New subscription' : profileDraft.type === 'node' ? 'New node' : 'New SOCKS5 proxy')} />
          {profileDraft.type === 'subscription' && <><label>{t('Subscription URL')}</label><input className="mono" type={revealSensitive ? 'text' : 'password'} autoComplete="off" value={profileDraft.url} onChange={e => setProfileDraft({ ...profileDraft, url: e.target.value })} placeholder="https://…" /><label>{t('Refresh interval (minutes)')}</label><input type="number" min="1" value={profileDraft.refresh_minutes} onChange={e => setProfileDraft({ ...profileDraft, refresh_minutes: +e.target.value })} /></>}
          {profileDraft.type === 'node' && <><label>{t('Node chain (one hop per line)')}</label><textarea className="mono" rows="5" spellCheck="false" value={profileDraft.value} onChange={e => setProfileDraft({ ...profileDraft, value: e.target.value })} placeholder={t('vless://first-hop…\nsocks5://final-exit…')} /><p className="u-note">{t('Enter hops in traffic order. The first line is reached first; the last line is the public exit.')}</p></>}
          {profileDraft.type === 'socks5' && <div className="u-form-grid"><div><label>{t('Server')}</label><input className="mono" value={profileDraft.server} onChange={e => setProfileDraft({ ...profileDraft, server: e.target.value })} placeholder="proxy.example.com" /></div><div><label>{t('Port')}</label><input type="number" min="1" max="65535" value={profileDraft.port} onChange={e => setProfileDraft({ ...profileDraft, port: +e.target.value })} /></div><div><label>{t('Username (optional)')}</label><input value={profileDraft.username} onChange={e => setProfileDraft({ ...profileDraft, username: e.target.value })} /></div><div><label>{t('Password (optional)')}</label><input type={revealSensitive ? 'text' : 'password'} autoComplete="new-password" value={profileDraft.password} onChange={e => setProfileDraft({ ...profileDraft, password: e.target.value })} /></div></div>}
          {profileDraft.type === 'cellular_sim' && <><label>SIM</label><RichSelect
            ariaLabel="SIM"
            value={profileDraft.iccid}
            placeholder={t('Select a SIM…')}
            options={[
              { value: '', title: t('Select a SIM…') },
              ...selectableModems.map(modem => buildModemSimOption(modem, t)),
            ]}
            onChange={val => setProfileDraft({ ...profileDraft, iccid: val })}
          /><p className="u-note">{t('If the SIM is unplugged, the exit fails closed. Reinsert the same ICCID anywhere and it can recover without editing this profile.')}</p></>}
        </div>
        <div className="u-modal-actions"><button className="btn btn-ghost" onClick={() => setProfileDraft(null)}>{t('Cancel')}</button><button className="btn btn-primary" disabled={!draftReady} onClick={confirmAddProfile}>{t('Add to proxy library')}</button></div>
      </div>
    </div>}
    </fieldset>
  </div>
}
