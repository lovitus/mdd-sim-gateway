import { dialogs } from '../../dialogs.js'
import React, { useEffect, useRef, useState } from 'react'
import { api } from '../api.js'
import { isHostOnlyLine } from '../../goV1Adapter.js'
import { simPINIdentity, pinProof, runtimeNetworkSelection } from '../lineAdapter.js'
import ProvisionActions from './ProvisionActions.jsx'
import ReaderSetupActions from './ReaderSetupActions.jsx'
import { useI18n } from '../i18n.jsx'
import { buildRichLineOption, compactReaderName, formatMiddleEllipsis, lineCompositeStatus } from '../linePresentation.js'
import RichSelect from './RichSelect.jsx'
import { useReaderIMEI } from '../useReaderIMEI.js'
import { simHomeCountry } from '../../simCountry.js'

const emptyInstance = () => ({
  id: '', name: '', imsi: '', mcc: '', mnc: '', imei: '', imeisv: '', pin: '', reader: '', proxy_country: '',
  reader_index: 0, reader_port: '', msisdn: '', smsc: '', enabled: false, apn: 'ims', idr_mode: 'apn', cp_mode: 'auto',
  sip: { listen_addr: '0.0.0.0', webrtc: { enable: true } },
  debug: { asterisk: false, charon: false },
})

function Field({ label, children }) {
  return <div><label>{label}</label>{children}</div>
}

// Keep the existing line-change remount boundary except when discovery publishes
// this editor's own claim, including its pending Save. Device/card changes remount outside.
export default function SimConfigBoundary(props) {
  const lineID = String(props.targetDevice?.instance_id || '')
  const [owner,setOwner] = useState({lineID,claimedLineID:'',generation:0})
  if (owner.lineID !== lineID) {
    const ownPublication = !owner.lineID && lineID === owner.claimedLineID
    setOwner({lineID,claimedLineID:'',generation:owner.generation + (ownPublication ? 0 : 1)})
  }
  return <SimConfig key={owner.generation} {...props}
    onClaimedDraft={id => setOwner(value => ({...value,claimedLineID:String(id)}))}/>
}

function SimConfig({ instances, selected, refresh, cards, setSelected, targetDevice: physicalDevice, devices = [], onClaimedDraft, onNavigateToHardware }) {
  const { t } = useI18n()
  const [editorMode,setEditorMode] = useState(physicalDevice?.present === false ? 'saved' : 'current')
  const targetDevice=editorMode==='current' ? physicalDevice : null
  const [readers, setReaders] = useState([])
  const [card, setCard] = useState(null)
  const [pin, setPin] = useState('')
  const [pinMsg, setPinMsg] = useState('')
  const [form, setForm] = useState(emptyInstance())
  const [saving, setSaving] = useState(false)
  const [loadingConfiguration, setLoadingConfiguration] = useState(false)
  const [detecting,setDetecting]=useState(false)
  const [deleting, setDeleting] = useState(false)
  const [creating, setCreating] = useState(false)
  const [savedLineId, setSavedLineId] = useState('')
  const [smscMode, setSmscMode] = useState('auto')   // 'auto' = read from SIM, 'manual' = typed
  const currentFormID = useRef('')
  const newLineClaim = useRef({})
  const currentTarget = useRef('')
  const draftEpoch = useRef(0)
  const editEpoch = useRef(0)
  const formElement = useRef(null)
  const adoptedDraft = useRef(null)
  const mounted = useRef(false)
  useEffect(() => { mounted.current = true; return () => { mounted.current = false } }, [])
  const binding = useReaderIMEI(targetDevice)
  const mutationBusy = useRef(false)
  const [proof, setProof] = useState(null)
  const [pinConfiguration, setPinConfiguration] = useState(null)
  const [pinBusy, setPinBusy] = useState(false)
  const pinEpoch = useRef(0)
  useEffect(() => {
    ++pinEpoch.current; setProof(null); setPinConfiguration(null); setPin(''); setPinMsg(''); setCard(null)
  }, [targetDevice?.id, targetDevice?.sim?.iccid, targetDevice?.sim?.present, targetDevice?.go_device?.process_generation, targetDevice?.go_device?.modem?.sim_session_generation, targetDevice?.go_device?.reader?.session_generation, form.id])
  currentFormID.current = form.id
  currentTarget.current=JSON.stringify([targetDevice?.id,targetDevice?.sim?.iccid,targetDevice?.present,targetDevice?.stale,targetDevice?.observed_only,
    targetDevice?.go_device?.agent_id,targetDevice?.go_device?.process_generation,
    targetDevice?.go_device?.reader?.reader_name,targetDevice?.go_device?.reader?.session_generation])
  // Capability is authoritative; do not depend on a transport/type label that an older
  // device-list adapter may omit.  A reserved VPCD name is not proof of APDU access.
  const providerOnly = targetDevice?.sim?.apdu_available === false
  const actualNetwork = runtimeNetworkSelection(instances,form.id)

  // Reader order is display-only. Hardware actions use the selected typed device.
  useEffect(() => {
    setReaders(cards.filter(card => card.name).map(card => card.name))
  }, [cards.map(card => `${card.agent_id}:${card.name}`).join('|')])
  const boundLineId = String(targetDevice?.instance_id || '')
  const editorLineId = boundLineId || savedLineId
  const managedSelected = instances.find(line => String(line.id) === editorLineId) ||
    (selected && String(selected.id) === editorLineId ? selected : null)
  // One target owns both reset and hydration. Global selection is only a mirror;
  // it must not race a physical-device effect that erases a saved-line load.
  useEffect(() => {
    let cancelled = false
    const epoch = ++draftEpoch.current
    setSelected(editorLineId || null)
    setCard(null); setProof(null); setPinMsg('')
    const adopted = adoptedDraft.current
    if (adopted && adopted.id === editorLineId && adopted.mode === editorMode && adopted.target === currentTarget.current) {
      // The claim supplied the exact baseline plus edits before its Save. This
      // is still the same operation, whether the PUT is pending or has failed.
      setLoadingConfiguration(false)
      return
    }
    adoptedDraft.current = null
    if (editorLineId) {
      setLoadingConfiguration(true)
      setCreating(managedSelected?.provisioning_state === 'draft')
      setForm({...emptyInstance(),...managedSelected,id:editorLineId})
      api.lineConfiguration(editorLineId).then(value => {
        if (cancelled || draftEpoch.current !== epoch) return
        setCreating(value.provisioning_state === 'draft')
        setForm({...emptyInstance(),...managedSelected,...value})
      }).catch(error => { if (!cancelled && draftEpoch.current === epoch) setPinMsg(error.message) })
        .finally(() => { if (!cancelled) setLoadingConfiguration(false) })
      return () => { cancelled = true }
    }
    setLoadingConfiguration(false)
    setForm(emptyInstance())
    setCreating(false)
    // Only an unconfigured, present current device seeds a new-card form.
    // An empty saved selection or offline device must remain unselected.
    if (!targetDevice || targetDevice.present === false || targetDevice.sim?.present === false) return
    const wanted = targetDevice.reader || targetDevice.name
    const index = Math.max(0, readers.findIndex((reader) => reader === wanted))
    setCreating(true)
    const sim = targetDevice.sim || {}
    setCard(sim.iccid || sim.imsi ? {
      present: sim.present !== false, iccid: sim.iccid || '', imsi: sim.imsi || '',
      pin_enabled: null, identity_source: sim.identity_source || '',
    } : null)
    setPin(''); setPinMsg('')
    setForm({ ...emptyInstance(), reader_index: index,
      reader_port: (cards.find((item) => item.index === index) || {}).reader_port || '',
      imsi: sim.imsi || '', mcc: sim.mcc || '', mnc: sim.mnc || '',
      msisdn: sim.number || '', proxy_country: simHomeCountry(sim.mcc),
      smsc: sim.smsc || targetDevice.sms_diagnostics?.service_center || '' })
  }, [editorMode, editorLineId, targetDevice?.id,
    targetDevice?.sim?.iccid, targetDevice?.present, targetDevice?.sim?.present]) // eslint-disable-line react-hooks/exhaustive-deps
  // Keep the reader selection valid for the CURRENT hardware. A stored reader_index can be
  // stale — saved when more readers were attached — and point past the live reader list; the
  // <select> then has no matching option and "Detect card" probes a phantom reader ("No SIM
  // card in reader N"). Clamp any out-of-range index back onto a reader that actually exists.
  useEffect(() => {
    if (!readers.length) return
    setForm((f) => (f.reader_index >= readers.length || f.reader_index < 0)
      ? { ...f, reader_index: 0 } : f)
  }, [readers.length])
  // Keep the "PIN saved?" indicator in sync when it changes server-side (delete-PIN,
  // start-with-PIN) without a full line switch — mirror the fresh value onto the form.
  useEffect(() => { if (managedSelected) setForm((f) => ({ ...f, has_pin: managedSelected.has_pin })) }, [managedSelected?.has_pin])

  const upd = (patch) => { ++draftEpoch.current; ++editEpoch.current; setForm((f) => ({ ...f, ...patch })) }
  const updSip = (patch) => { ++draftEpoch.current; ++editEpoch.current; setForm((f) => ({ ...f, sip: { ...f.sip, ...patch } })) }
  // The reader index to act on, clamped to a reader that currently exists (never probe a
  // stale/out-of-range index that would report a phantom empty reader).
  const readerIdx = () => (form.reader_index >= 0 && form.reader_index < readers.length) ? form.reader_index : 0
  // Stable USB port path of a reader index (from the live card monitor). A line binds to this
  // port, not the enumeration index, so it sticks to the physical reader socket even when pcscd
  // re-enumerates two identical readers in a different order.
  const portForIdx = (i) => (cards.find((c) => c.index === i) || {}).reader_port || ''

  const detect = async () => {
    if(mutationBusy.current)return
    mutationBusy.current=true;setDetecting(true)
    const epoch=pinEpoch.current,target=currentTarget.current
    const current=()=>pinEpoch.current===epoch && currentTarget.current===target
    setPinMsg(t('Detecting…'))
    try {
      const c=await api.detect(targetDevice)
      if(!current())return
      // OS modem providers expose subscriber identity without raw APDU access. Use their
      // authoritative snapshot instead of probing a reserved-but-disconnected VPCD slot.
      // PC/SC and APDU-capable modems keep the full card/PIN path below.
      if (providerOnly) {
        setCard(c)
        upd({ imsi: c.imsi || form.imsi, mcc: c.mcc || form.mcc,
          mnc: c.mnc || form.mnc, msisdn: c.number || form.msisdn,
          ...(smscMode==='auto' && c.smsc ? {smsc:c.smsc} : {}) })
        setPinMsg(c.imsi ? t('Card identity read from the modem provider.')
          : t('Only ICCID is available from this modem provider.'))
        return
      }
      setCard(c)
      if (!c.present) {
        setPinMsg(t('No SIM card in this reader.'))
        return
      }
      const patch = { imsi: c.imsi || form.imsi, mcc: c.mcc || form.mcc, mnc: c.mnc || form.mnc }
      if (c.smsc && smscMode === 'auto') patch.smsc = c.smsc   // SMSC from the SIM (EF_SMSP)
      if (c.imsi) patch.reader = `imsi:${c.imsi}`
      // Bind the line to the reader's stable physical USB port (from the detected card, else the
      // live monitor). Persisted so start-time re-resolves the correct index for this socket.
      const port = c.reader_port || portForIdx(readerIdx())
      if (port) patch.reader_port = port
      upd(patch)
      if(c.identity_state==='pin_required' || c.error_code==='reader_sim_pin_required'){
        setPinMsg(t('This SIM requires PIN verification. Detection did not submit a PIN.'))
      }else if(c.identity_state && c.identity_state!=='ready' || !c.imsi){
        setPinMsg(`${t('SIM identity is incomplete; detection did not verify a PIN.')} ${t(c.error_code || 'reader_sim_identity_unavailable')} (${c.error_code || c.identity_state || 'unavailable'})`)
      }else if(!c.smsc && !form.smsc){
        setPinMsg(t('SIM identity read, but no SMS centre was returned. Select Manual and enter the carrier SMSC, then save and enable VoWiFi.'))
      }else{
        setPinMsg(t('Current SIM read. Save the configuration, then enable VoWiFi.'))
      }
    } catch (e) { if(current())setPinMsg(`${t('Error')}: ${t(e.message)}`) }
    finally {mutationBusy.current=false;setDetecting(false)}
  }

  const checkPINStatus = async () => {
    if (mutationBusy.current) return
    mutationBusy.current = true; setPinBusy(true); setProof(null); setPinConfiguration(null)
    const epoch = pinEpoch.current
    try {
      const target = simPINIdentity(targetDevice,form.iccid)
      const operation = crypto.randomUUID()
      const result = await api.simPIN({operation_id:operation,...target,action:'status'})
      if (pinEpoch.current !== epoch) return
      setProof(pinProof(result,operation,target)); setPinConfiguration(result.configuration || null)
      setPinMsg(`${result.state} · ${result.attempts_remaining ?? '?'} ${t('attempts remaining')}`)
    } catch (error) { if (pinEpoch.current === epoch) setPinMsg(error.message) }
    finally { mutationBusy.current = false; setPinBusy(false) }
  }
  const verifyPin = async (saveOnAgent = false) => {
    if (mutationBusy.current) return
    const epoch = pinEpoch.current
    try {
      const target = simPINIdentity(targetDevice,form.iccid)
      if (!proof || proof.target !== JSON.stringify(target) || !/^\d{4,8}$/.test(pin)) throw new Error('sim_pin_preflight_required')
      if (saveOnAgent && !pinConfiguration?.revision) throw new Error('sim_pin_configuration_unavailable')
      mutationBusy.current = true; setPinBusy(true)
      const preflight = proof.operation
      setProof(null)
      const result = await api.simPIN({operation_id:crypto.randomUUID(),...target,
        action:saveOnAgent ? 'verify_save' : 'verify',pin,preflight_operation_id:preflight,
        ...(saveOnAgent ? {expected_config_revision:pinConfiguration.revision} : {})})
      if (pinEpoch.current !== epoch) return
      setPinConfiguration(result.configuration || null)
      setPinMsg(result.state || 'unknown')
      await refresh()
    } catch (error) { if (pinEpoch.current === epoch) setPinMsg(error.message) }
    finally { if (pinEpoch.current === epoch) setPin(''); mutationBusy.current = false; setPinBusy(false) }
  }
  // The standalone Save and the bounded activation share this result-bearing
  // operation. Its caller owns the mutation lock; failures never mean success.
  const saveConfiguration = async ({beforePublish = () => {}, beforeDispatch = () => {}} = {}) => {
    const forId = form.id
    const forTarget=currentTarget.current
    const forEdit=editEpoch.current
    let claimedID = ''
    const current = () => mounted.current && currentTarget.current === forTarget && editEpoch.current === forEdit &&
      (currentFormID.current === forId || (claimedID && currentFormID.current === claimedID))
    const adoptClaim = draft => {
      if (!current()) return false
      beforePublish(draft)
      claimedID = String(draft.id)
      adoptedDraft.current = {id:claimedID,mode:editorMode,target:forTarget}
      onClaimedDraft(claimedID)
      setForm({...emptyInstance(),...draft});setSavedLineId(claimedID);setSelected(claimedID)
      return true
    }
    setSaving(true)
    try {
      const rawMnc = String(form.mnc || '').trim()
      const body = { ...form, mnc: rawMnc }
      // Saving fields is not lifecycle consent, including a previously armed start.
      body.enabled = form.__catalog_line?.enabled === true
      if (!creating && managedSelected?.id) body.original_id = String(managedSelected.id)
      const editedNumber = String(form.msisdn || '').trim() !== String(managedSelected?.msisdn || '').trim()
      if (editedNumber) body.msisdn_source = String(form.msisdn || '').trim() ? 'manual' : ''
      // Strip runtime-only fields that ride along on the instance object from /api/instances
      // (they are computed per-request, not config — never persist them).
      delete body.status; delete body.has_pin
      // PIN is managed only by the explicit Agent actions, never by catalog saves.
      delete body.pin
      // Device identity belongs to the physical modem/reader and is managed on the
      // Hardware tab. Never let a stale SIM form overwrite the current hardware snapshot.
      delete body.imei; delete body.imeisv
      // A Windows/system-managed modem can expose ICCID/IMSI/SMS without exposing raw SIM
      // APDUs.  It still needs an editable ICCID-scoped line record for the user-supplied
      // MSISDN/SMSC and message history, but provisioning must not pretend VoWiFi can start.
      // Save that record stopped; a future APDU-capable attachment can use the same ICCID.
      const res = await api.saveInstance(body,targetDevice,newLineClaim.current,adoptClaim,()=>{
        if (!current()) throw new Error(t('SIM or configuration changed; review again.'))
        beforeDispatch()
      })
      if (!current()) throw new Error(t('SIM or configuration changed; review again.'))
      beforePublish(res)
      adoptedDraft.current = null
      setForm({...emptyInstance(),...res})
      setSavedLineId(String(res.id));setSelected(String(res.id))
      setCreating(res.provisioning_state === 'draft')
      setPinMsg(t('Configuration saved.'))
      await refresh()
      return res
    } catch (e) {
      if(e.createdDraft)adoptClaim(e.createdDraft)
      throw e
    } finally {
      if (mounted.current) setSaving(false)
    }
  }
  const save = async () => {
    if (mutationBusy.current) return
    mutationBusy.current = true
    try { await saveConfiguration() }
    catch (error) { if (mounted.current) await dialogs.alert(error.message) }
    finally { mutationBusy.current = false }
  }

  const softDel = async () => {
    if (mutationBusy.current) return
    mutationBusy.current = true
    setDeleting(true)
    const forId = form.id, revision = form.__catalog_revision
    const lineLabel = form.name || form.id
    try {
      if (!(await dialogs.confirm(t('Archive line {name}? Disable and stop it first. Settings and history are retained; restoration keeps it disabled.', { name: lineLabel })))) return
      await api.softDeleteInstance(forId, revision)
      if (currentFormID.current !== forId) { await refresh(); return }
      setSelected(null)
      setSavedLineId('')
      setForm(emptyInstance())
      await refresh()
      setPinMsg(t('SIM line moved to Recycle Bin (Soft-deleted).'))
    } catch (error) { (await dialogs.alert(error.message)) }
    finally { mutationBusy.current = false; setDeleting(false) }
  }


  const deleteSavedPin = async () => {
    if (mutationBusy.current || !pinConfiguration?.configured || !pinConfiguration.revision) return
    if (!(await dialogs.confirm(t('Remove the saved PIN from this Agent? The SIM card itself will not be changed.')))) return
    mutationBusy.current = true; setPinBusy(true)
    const epoch = pinEpoch.current
    try {
      const target = simPINIdentity(targetDevice,form.iccid)
      const result = await api.simPIN({operation_id:crypto.randomUUID(),...target,action:'remove_saved',
        pin:'',expected_config_revision:pinConfiguration.revision})
      if (pinEpoch.current !== epoch) return
      setPinConfiguration(result.configuration || null); setProof(null); setPin('')
      setPinMsg(result.state || 'unknown')
      await refresh()
    } catch (error) { if (pinEpoch.current === epoch) setPinMsg(error.message) }
    finally { mutationBusy.current = false; setPinBusy(false) }
  }
  const missing = targetDevice?.provisioning?.missing || []
  const missingLabels = { imsi: 'IMSI / PIN', imei: 'IMEI', smsc: t('SMS centre (SMSC)') }
  const imeiReady = !!binding.imei && !binding.loading && !binding.error
  const managedInstances = (instances || []).filter(line => !isHostOnlyLine(line))
  const existingLine = managedInstances.some(line => String(line.id) === String(form.id))
  const hostOnlySelected = isHostOnlyLine(managedSelected) || isHostOnlyLine(form) || isHostOnlyLine(form.__catalog_line) || isHostOnlyLine(targetDevice)
  const onSaved = value => {adoptedDraft.current=null;setForm({...emptyInstance(),...value});setCreating(value.provisioning_state==='draft');setSavedLineId(String(value.id));setSelected(String(value.id))}
  const readerSetup = targetDevice?.device_type==='reader' && !hostOnlySelected
  const changeEditorMode = mode => {
    if (mode === editorMode) return
    ++draftEpoch.current
    ++editEpoch.current
    adoptedDraft.current = null
    setSavedLineId('')
    setEditorMode(mode)
  }

  return (
    <div ref={formElement} style={{ maxWidth: 1000, minWidth: 0 }}>
      <div className="u-editor-tabs" role="tablist" aria-label={t('SIM editing target')}>
        <button role="tab" aria-selected={editorMode==='current'} className={editorMode==='current' ? 'active' : ''} disabled={saving || loadingConfiguration || !physicalDevice || physicalDevice.present===false} onClick={()=>changeEditorMode('current')}>{t('Current SIM')}</button>
        <button role="tab" aria-selected={editorMode==='saved'} className={editorMode==='saved' ? 'active' : ''} disabled={saving || loadingConfiguration} onClick={()=>changeEditorMode('saved')}>{t('Manage saved lines')}</button>
      </div>
      {editorMode==='saved' && <div className="u-saved-lines">
        <div><label>{t('Saved SIM line')}</label><p>{t('Select a saved SIM line to edit or delete it. This list does not depend on whether its former device is connected.')}</p></div>
        <RichSelect
          ariaLabel={t('Saved SIM line')}
          value={boundLineId || savedLineId}
          disabled={saving || loadingConfiguration || !!boundLineId}
          placeholder={t('Choose a saved line')}
          options={[
            { value: '', title: t('Choose a saved line'), statusTone: 'muted' },
            ...managedInstances.map(line => buildRichLineOption(line, { cards, devices, translate: t })),
          ]}
          onChange={value => {
            if (value === savedLineId) return
            ++draftEpoch.current
            ++editEpoch.current
            setSavedLineId(value)
          }}
        />
      </div>}
      {readerSetup && <ReaderSetupActions form={form} device={targetDevice} save={save} saveConfiguration={saveConfiguration} onSaved={onSaved}
        editorVersion={editEpoch.current} onNavigateToHardware={onNavigateToHardware} onReadIdentity={detect}
        onFocusField={field=>formElement.current?.querySelector(`[data-setup-field="${field}"]`)?.focus()}
        refresh={refresh} operationLock={mutationBusy} blocked={saving || deleting || detecting || pinBusy || loadingConfiguration} imeiReady={imeiReady}/>
      }
      {!!savedLineId && !!targetDevice?.sim?.iccid && !!managedSelected?.iccid &&
        String(targetDevice.sim.iccid) !== String(managedSelected.iccid) &&
        <div className="u-note" style={{ marginBottom: 14 }}>
          {t('This saved line belongs to another ICCID. Selecting it only opens that saved record; it does not bind it to the current SIM.')}
        </div>}
      {creating && !readerSetup && <div className="u-note" style={{ marginBottom: 14 }}>
        <b>{t(form.__catalog_revision ? 'Disabled draft' : 'Unconfigured SIM')}</b><br />
        {providerOnly && targetDevice?.go_device?.modem?.at_control?.sim_apdu_on_demand
          ? t('SIM APDU is available on demand. Automatic setup must prepare it and read the card identity before VoWiFi can start; this is not an unsupported modem.')
          : providerOnly
          ? t('The operating-system modem provider exposes identity and SMS, but not raw APDU access. You can edit and save the number, SMS centre and line metadata; VoWiFi remains unavailable until an APDU-capable function is present.')
          : t('Claim the SIM, save its configuration, then verify and provision the hardware.')}
        {!!missing.length && <div style={{ marginTop: 6 }}>{t('Missing information')}: {missing.map(key => missingLabels[key] || key).join('、')}</div>}
      </div>}
      {hostOnlySelected && <div role="status" className="u-note" style={{ marginBottom: 14 }}>
        {t('This line is managed exclusively by its hosting Agent (host_only). Hardware, SIM, proxy, and lifecycle controls are disabled here.')}
      </div>}
      <fieldset disabled={saving || loadingConfiguration || hostOnlySelected} style={{minWidth:0,border:0,padding:0}}>
      <div className="mdd-sim-layout">
      {/* Card / PIN panel */}
      <div className="card" style={{ padding: 20 }}>
        <h3 style={{ marginTop: 0 }}>{t('SIM card')}</h3>
        <Field label={t('Reader')}>
          {targetDevice ? <input readOnly value={targetDevice.go_device?.reader?.reader_name || targetDevice.reader || targetDevice.name || ''} /> : <RichSelect
            ariaLabel={t('Reader')}
            value={readers.length ? String(form.reader_index ?? 0) : ''}
            disabled={!readers.length}
            placeholder={t('No readers')}
            options={readers.map((r, i) => {
              const slotCard = (cards || []).find(c => c.index === i || c.name === r)
              const port = portForIdx(i)
              return {
                value: String(i),
                title: `[${t('Slot')} ${i}] ${compactReaderName(r)}`,
                iccid: slotCard?.iccid || '',
                status: slotCard?.present ? t('Online') : t('Empty'),
                statusTone: slotCard?.present ? 'ready' : 'muted',
                badges: [port ? `USB ${port}` : '', slotCard?.agent_id || ''].filter(Boolean),
                keywords: [r, port, slotCard?.iccid, slotCard?.agent_id].filter(Boolean),
              }
            })}
            onChange={val => upd({ reader_index: +val, reader_port: portForIdx(+val) || form.reader_port })}
          />}
        </Field>
        {form.reader_port &&
          <div className="mono" style={{ fontSize: 11, color: 'var(--text-mute)', marginTop: 4 }}>
            {t('Bound to USB port {port} (stable across reader re-enumeration)', { port: form.reader_port })}
          </div>}
        <button className="btn btn-ghost" style={{ marginTop: 10 }} onClick={detect} disabled={detecting || saving || deleting || pinBusy || !targetDevice}>{detecting ? t('Detecting…') : providerOnly ? t('Refresh SIM identity') : t('Detect card')}</button>
        {card && (
          <div className="mono" style={{ fontSize: 12, color: card.present ? 'var(--text-dim)' : '#ef4444', marginTop: 12, lineHeight: 1.6 }}>
            {card.present ? (<>
              ICCID: {card.iccid || '—'}<br />IMSI: {card.imsi || t('(locked)')}<br />
              {card.reader_port && <>{t('USB port')}: {card.reader_port}<br /></>}
              PIN: {card.pin_enabled == null ? t('Unknown') : card.pin_enabled ? t('enabled, {tries} tries', { tries: card.pin_tries }) : t('disabled')}
            </>) : (<>{t('No SIM card in this reader.')}</>)}
          </div>
        )}
        <hr style={{ borderColor: 'var(--border)', margin: '16px 0' }} />
        <Field label={t('SIM PIN (CHV1)')}>
          <input type="password" autoComplete="off" inputMode="numeric" maxLength={8} value={pin} disabled={!proof || pinBusy} onChange={(e) => setPin(e.target.value.replace(/\D/g,''))} placeholder={t('Current SIM PIN')} />
        </Field>
        <div style={{ display: 'flex', gap: 8, marginTop: 10, flexWrap: 'wrap' }}>
          <button className="btn btn-ghost" onClick={checkPINStatus} disabled={pinBusy || !targetDevice?.sim?.iccid || targetDevice?.sim?.present === false || targetDevice?.present === false}>{t('Check PIN status')}</button>
          <button className="btn btn-primary" onClick={() => verifyPin(false)} disabled={pinBusy || !proof || !/^\d{4,8}$/.test(pin)}>{t('Verify once')}</button>
          <button className="btn btn-ghost" onClick={() => verifyPin(true)} disabled={pinBusy || !proof || !pinConfiguration?.revision || !/^\d{4,8}$/.test(pin)}>{t('Verify and save on Agent')}</button>
          {pinConfiguration?.configured &&
            <button className="btn btn-ghost" disabled={pinBusy} style={{ color: '#ef4444' }} onClick={deleteSavedPin}>{t('Delete saved PIN')}</button>}
        </div>
        {form.id && (
          <div style={{ fontSize: 12, color: 'var(--text-mute)', marginTop: 8 }}>
            {t(!pinConfiguration ? 'Saved PIN status unknown' : pinConfiguration.configured ? 'Saved on Agent' : 'Not saved on Agent')}
          </div>
        )}
        {pinMsg && <div style={{ fontSize: 13, marginTop: 10, color: pinMsg.includes('OK') || pinMsg.includes('read') || pinMsg === 'Saved.' || pinMsg.includes('deleted') ? '#22c55e' : '#eab308' }}>{pinMsg}</div>}
      </div>

      {/* Instance form */}
      <div className="card" style={{ padding: 20 }}>
        <h3 style={{ marginTop: 0 }}>{t('Line configuration')}</h3>
        {!readerSetup && <label><input type="checkbox" checked={form.enabled === true} disabled readOnly />{t('Enabled in Provider catalog')}</label>}
        <div className="mdd-sim-fields">
          {!creating && <Field label={t('Instance ID')}><input className="mono" value={form.id} readOnly title={t('Assigned by the system and cannot be changed.')} /></Field>}
          <Field label={t('Name')}><input value={form.name} onChange={(e) => upd({ name: e.target.value })} placeholder="Telus" /></Field>
          <Field label="IMSI"><input data-setup-field="imsi" className="mono" value={form.imsi} onChange={(e) => upd({ imsi: e.target.value })} /></Field>
          <Field label="MCC"><input data-setup-field="mcc" value={form.mcc} onChange={(e) => upd({ mcc: e.target.value })} /></Field>
          <Field label="MNC"><input data-setup-field="mnc" value={form.mnc} onChange={(e) => upd({ mnc: e.target.value })} /></Field>
          <Field label={t('Proxy country override')}><input data-setup-field="country" className="mono" value={form.proxy_country || ''} maxLength={2}
            onChange={(e) => upd({ proxy_country: e.target.value.replace(/[^a-z]/gi, '').toLowerCase() })}
            placeholder={t('Choose an exit country')} />
            <button type="button" className="btn btn-ghost" disabled={!simHomeCountry(form.mcc)} onClick={() => upd({proxy_country:simHomeCountry(form.mcc)})}>{t('Use SIM home country')}{simHomeCountry(form.mcc) ? ` (${simHomeCountry(form.mcc).toUpperCase()})` : ''}</button></Field>
          <Field label={t('Phone number (MSISDN)')}><input className="mono" value={form.msisdn} onChange={(e) => upd({ msisdn: e.target.value })} placeholder={t('auto-learned')} /></Field>
          <Field label={t('SMS centre (SMSC)')}>
            <div style={{ display: 'flex', gap: 12, marginBottom: 6, fontSize: 13 }}>
              <label style={{ display: 'flex', alignItems: 'center', gap: 5, cursor: 'pointer' }}>
                <input type="radio" name="scmode" checked={smscMode === 'auto'} style={{ width: 'auto' }}
                  onChange={() => { setSmscMode('auto'); if (card?.smsc) upd({ smsc: card.smsc }) }} />{t('Auto (from SIM)')}
              </label>
              <label style={{ display: 'flex', alignItems: 'center', gap: 5, cursor: 'pointer' }}>
                <input type="radio" name="scmode" checked={smscMode === 'manual'} style={{ width: 'auto' }}
                  onChange={() => setSmscMode('manual')} />{t('Manual')}
              </label>
            </div>
            <input data-setup-field="smsc" className="mono" value={form.smsc} readOnly={smscMode === 'auto'}
              onChange={(e) => upd({ smsc: e.target.value })}
              placeholder={smscMode === 'auto' ? t('detect card / verify PIN to read from SIM') : '+1...'}
              style={smscMode === 'auto' ? { opacity: .7 } : undefined} />
          </Field>
          {!creating && <Field label="ICCID"><input className="mono" value={form.iccid || ''} readOnly /></Field>}
          <Field label="APN"><input className="mono" value={form.apn ?? 'ims'} onChange={(e) => upd({ apn: e.target.value })} placeholder="ims" /></Field>
          <Field label={t('ePDG identity (IDr)')}>
            <select value={form.idr_mode ?? 'apn'} onChange={(e) => upd({ idr_mode: e.target.value })}>
              <option value="apn">{t('Bare APN (default)')}</option>
              <option value="fqdn">APN-FQDN</option>
            </select>
          </Field>
          <Field label={t('IMS address family (CP)')}>
            <select value={form.cp_mode ?? 'auto'} onChange={(e) => upd({ cp_mode: e.target.value })}>
              <option value="auto">{t('Auto-detect (recommended)')}</option>
              <option value="dual">{t('Dual-stack (IPv4+IPv6)')}</option>
              <option value="v6">{t('IPv6 only')}</option>
              <option value="v4">{t('IPv4 only')}</option>
            </select>
            {form.cp_mode && form.cp_mode !== 'auto' && form.cp_mode_source === 'auto' && (
              <div style={{ fontSize: 11, color: 'var(--text-mute)', marginTop: 2 }}>
                {t('Auto-detected: {mode}. Switch back to Auto-detect to re-probe.', { mode: form.cp_mode.toUpperCase() })}
              </div>
            )}
          </Field>
        </div>
        <p className="u-note">{imeiReady
          ? t('The IMEI is inherited from this device’s Hardware settings.')
          : t('Set a 15-digit IMEI on the Hardware tab before starting VoWiFi.')}</p>
        <p className="u-note">{t('Desired IMS network')}: {form.apn || 'ims'} · {form.idr_mode || 'apn'} · {form.cp_mode || 'auto'}<br/>{t('Actual IMS network')}: {actualNetwork.responderID || '—'} · {actualNetwork.pdnFamily || '—'}</p>
        <div style={{ fontSize: 11, color: 'var(--text-mute)', marginTop: 4 }}>
          {t('IDr help')}
        </div>
        <div style={{ fontSize: 11, color: 'var(--text-mute)', marginTop: 4 }}>
          {t('IMS address family help')}
        </div>

        <details style={{ marginTop: 12 }}>
          <summary>{t('Advanced IMS identity')}</summary>
          <p className="u-note">{t('Carrier defaults are applied automatically. Change these fields only when required by the carrier.')}</p>
          <div className="mdd-sim-fields">
            <Field label="P-Access-Network-Info (PANI)">
              <input className="mono" value={form.sip.pani || ''} onChange={(e) => updSip({ pani: e.target.value })}
                placeholder={t('Automatic carrier default')} />
            </Field>
            <Field label={t('IMS access type')}>
              <input className="mono" value={form.sip.access_type || ''} onChange={(e) => updSip({ access_type: e.target.value })}
                placeholder={t('Automatic carrier default')} />
            </Field>
          </div>
          <label style={{ marginTop: 8 }}>
            <input type="checkbox" style={{ width: 'auto', marginRight: 8 }} checked={!!form.sip.user_eq_phone}
              onChange={(e) => updSip({ user_eq_phone: e.target.checked })} />
            {t('Add ;user=phone to telephone-number SIP requests')}
          </label>
        </details>

        {!readerSetup && !hostOnlySelected && <div style={{ display: 'flex', gap: 8, marginTop: 18 }}>
          <button className="btn btn-primary" onClick={save} disabled={saving || deleting || detecting || pinBusy || (!form.__catalog_revision && !(creating && targetDevice?.present === true && targetDevice?.sim?.iccid && !targetDevice.stale && !targetDevice.observed_only))}>{t('Save')}</button>
        </div>}
        {!readerSetup && !hostOnlySelected && <ProvisionActions form={form} device={targetDevice} refresh={refresh} operationLock={mutationBusy} blocked={saving || deleting || detecting || pinBusy}
          onSaved={onSaved} />}
        {existingLine && !hostOnlySelected && <div className="u-line-delete" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 12 }}>
            <div>
              <h4 style={{ margin: 0 }}>{t('Move to Recycle Bin (Soft Delete)')}</h4>
              <p style={{ margin: '4px 0 0', fontSize: 12, color: 'var(--text-mute)' }}>{t('Disable and stop the line before archiving. Settings and history are retained; restoration keeps it disabled.')}</p>
            </div>
            <button className="btn btn-ghost" style={{ color: '#d97706', borderColor: '#fcd34d' }} disabled={deleting} onClick={softDel}>
              {t('Move to Recycle Bin')}
            </button>
          </div>
        </div>}

      </div>
      </div>
      </fieldset>
    </div>
  )
}
