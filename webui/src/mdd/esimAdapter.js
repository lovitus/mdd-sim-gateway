import { api as go } from '../api.js'
import { operationID } from '../goV1Adapter.js'

export function euiccReaderKey(card) { return JSON.stringify([card.agent_id || '', card.reader || card.name]) }

export function esimReaders(cards) {
  return cards.filter(card => card.present || (card.remote && (card.eid || card.iccid)))
    .map(card => ({...card,name:euiccReaderKey(card),displayName:card.name,
      online:card.present === true && !card.stale}))
    .sort((a,b) => Number(b.online)-Number(a.online) || (a.index ?? 999)-(b.index ?? 999))
}

export function relatedSIMReaders(card, readers) {
  if (!card?.iccid) return []
  const eids = value => (value.secure_elements?.length
    ? value.secure_elements.map(slot=>slot.euicc?.eid) : [value.euicc?.eid || value.eid]).filter(Boolean)
  const known = eids(card)
  return readers.filter(other => {
    if (other.name === card.name || other.iccid !== card.iccid) return false
    const candidate = eids(other)
    // ICCID identifies the active SIM, not the chip or its other profiles.
    return !known.length || !candidate.length || known.some(eid=>candidate.includes(eid))
  })
}

const downloadPointerPrefix = 'mdd_euicc_download_'
const downloadRecordPrefix = 'mdd_euicc_operation_'
const validDownload = value => /^\d{32}$/.test(value?.eid || '') && /^[a-zA-Z0-9_.:-]{1,128}$/.test(value?.operation_id || '')
const downloadRecordKey = value => `${downloadRecordPrefix}${value.eid}_${value.operation_id}`

// Keep only recovery identity and observations, never activation/confirmation codes.
export function rememberDownload(reader, receipt) {
  if (!validDownload(receipt)) throw new Error('euicc_download_identity_required')
  try {
    const key = downloadRecordKey(receipt)
    const previous = JSON.parse(localStorage.getItem(key) || 'null')
    if(!previous) {
      const records=storedDownloadReceipts()
      if(records.length>=128) {
        const oldest=[...records].reverse().find(record=>record.rejected || downloadView(record.job).certain)
        if(!oldest)throw new Error('unresolved download capacity reached')
        localStorage.removeItem(downloadRecordKey(oldest))
      }
    }
    const job = receipt.job
    const observed = job && (!job.operation_id || job.operation_id === receipt.operation_id) && (!job.eid || job.eid === receipt.eid)
      ? {state:job.state,stage:job.stage,code:job.code,updated_at:job.updated_at} : null
    const saved = {eid:receipt.eid,operation_id:receipt.operation_id,reader:reader || previous?.reader || '',
      created_at:previous?.created_at || Date.now(),job:previous?.job || null,rejected:previous?.rejected === true}
    if (observed && !downloadView(saved.job).certain) saved.job = observed
    if (receipt.rejected) saved.rejected = true
    localStorage.setItem(key,JSON.stringify(saved))
    return saved
  }
  catch {throw new Error('Download tracking could not be saved.')}
}
export function downloadReceipts() {
  // Snapshot keys before migrating; persistence must succeed before removal.
  const legacy=[]
  for(let index=0;index<localStorage.length;index++) {
    const key=localStorage.key(index)
    if(key?.startsWith(downloadPointerPrefix))legacy.push(key)
  }
  for(const key of legacy) {
    const value=JSON.parse(localStorage.getItem(key))
    if(!validDownload(value))continue
    rememberDownload(key.slice(downloadPointerPrefix.length),value)
    localStorage.removeItem(key)
  }
  return storedDownloadReceipts()
}
function storedDownloadReceipts() {
  const result = []
  for (let index=0;index<localStorage.length;index++) {
    const key=localStorage.key(index)
    if (!key?.startsWith(downloadRecordPrefix)) continue
    const value=JSON.parse(localStorage.getItem(key))
    if(!validDownload(value))throw new Error('Download tracking could not be read.')
    result.push(value)
  }
  return result.sort((a,b)=>b.created_at-a.created_at)
}
export function rememberedDownload(reader) {
  try {
    return downloadReceipts().find(record=>record.reader===reader && !record.rejected && !downloadView(record.job).certain) || null
  } catch {throw new Error('Download tracking could not be read.')}
}
export function forgetDownload(reader, receipt) {
  if (!validDownload(receipt)) return
  const saved=JSON.parse(localStorage.getItem(downloadRecordKey(receipt)) || 'null')
  if(!saved || (!saved.rejected && !downloadView(saved.job).certain)) return
  localStorage.removeItem(downloadRecordKey(receipt))
}
export function cachedDownloadReceipt(ses, pointer) {
  const target=pointer && ses.find(se=>se.eid===pointer.eid)
  if(pointer) return target?.download?.operation_id===pointer.operation_id ? {...pointer,job:target.download.job}
    : {...pointer,job:pointer.job || null,submit_error:'Download result unknown; only the original operation will be queried.'}
  const latest=ses.filter(se=>se.download?.job).sort((a,b)=>Date.parse(b.download.job.updated_at)-Date.parse(a.download.job.updated_at))[0]
  return latest ? {eid:latest.eid,...latest.download} : null
}
export function downloadRejectedBeforeDispatch(error) {
  return error?.status===400 && error?.code==='invalid_euicc_download_request' || error?.status===415 && error?.code==='json_required'
}

export function downloadView(job) {
  const terminal = ['completed','failed','canceled','uncertain'].includes(job?.state)
  return {step:job?.stage || 'queued',event:job?.state === 'completed' ? 'completed' : terminal ? 'error' : job?.state || 'unknown',
    done:job?.state === 'completed',error:terminal && job.state !== 'completed' ? job.code || job.state : '',
    metadata:job?.metadata ? {profileName:job.metadata.profile_name,serviceProviderName:job.metadata.service_provider_name} : null,
    terminal,
    certain:['completed','failed','canceled'].includes(job?.state),
  }
}

export function downloadFailureLabel(code, t = value => value) {
  const labels = {
    'euicc_rsp_8.8.2_3.1': 'SM-DP+ does not support the proposed CI public keys.',
    'euicc_rsp_8.8.4_3.7': 'SM-DP+ has no authentication certificate for a CI supported by this eUICC.',
    'euicc_rsp_8.1.2_6.1': 'SM-DP+ rejected the EUM certificate.',
    'euicc_rsp_8.1.3_6.1': 'SM-DP+ rejected the eUICC certificate.',
    euicc_tls_certificate_failed: 'HTTPS certificate verification failed.',
    euicc_dns_failed: 'SM-DP+ hostname resolution failed.',
    euicc_network_timeout: 'SM-DP+ network request timed out.',
    euicc_network_failed: 'SM-DP+ network connection failed.',
  }
  return labels[code] ? `${t(labels[code])} (${code})` : code
}

export function readerEuiccs(entries, key) {
  const [agent, reader] = JSON.parse(key)
  if (!agent && !reader) throw new Error('euicc_reader_identity_required')
  const exact = entries.filter(entry => entry.agent_id === agent && entry.reader_name === reader)
  if (exact.length) return exact
  if (typeof reader === 'string' && reader.startsWith('euicc:')) {
    const targetEID = reader.slice('euicc:'.length)
    return entries.filter(entry => entry.euicc?.eid === targetEID)
  }
  return exact
}

export function secureElementView(entry) {
  const euicc = entry.euicc
  return { id:euicc.eid, eid:euicc.eid, label:entry.slot_label || entry.slot_id,
    chipLabel: entry.chip_label || '',
    presenceState: entry.presence_state || (entry.observed_only ? 'offline' : 'active'),
    previousAgentId: entry.previous_agent_id || '',
    usbPortPath: entry.usb_port_path || '',
    observedOnly: entry.observed_only === true,
    defaultDpAddress:euicc.info?.addresses_available ? euicc.info.default_smdp_address || '' : undefined,
    freeSpace:euicc.info?.memory_available ? euicc.info.free_nvm_bytes : undefined,
    capabilities:euicc, download:euicc.download,
    error:euicc.profiles_available ? '' : 'euicc_profile_inventory_unavailable',
    profiles:(euicc.profiles || []).map(profile => ({...profile,
      profileState:profile.state, profileNickname:profile.nickname || '',
      profileName:profile.profile_name || '', serviceProviderName:profile.service_provider_name || '',
    })), notifications:[], notifications_read:false,
  }
}

export function profileInventoryAvailable(ses) {
  return ses.length > 0 && ses.every(se => se.capabilities?.profiles_available === true)
}

export function mergeReportedProfiles(ses, card) {
  if (!card?.present || card.stale) return ses
  const facts = card.secure_elements?.length ? card.secure_elements.map(slot=>slot.euicc) : [card.euicc]
  let changed=false
  const next=ses.map(se=>{
    const fact=facts.find(value=>value?.eid===se.eid && value.profiles_available===true)
    if(!fact)return se
    const profiles=secureElementView({euicc:fact}).profiles
    if(JSON.stringify(profiles)===JSON.stringify(se.profiles))return se
    changed=true
    return {...se,profiles,notifications:[],notifications_read:false}
  })
  return changed ? next : ses
}

export function profileRequest(action, target, nickname) {
  if (!target.eid || !target.profile) throw new Error('euicc_profile_identity_required')
  if (action === 'enable' && (target.profile.profileNickname || '').includes('[MDD-DELETED]')) throw new Error('euicc_profile_soft_deleted')
  const request = {operation_id:operationID(`mdd-euicc-${action}`)}
  if (action === 'nickname') return {...request,nickname,expected_nickname:target.profile.profileNickname || ''}
  if (!['enable','disable'].includes(action)) throw new Error('euicc_profile_action_unavailable')
  return {...request,expected_state:target.profile.profileState}
}

async function mutate(action, iccid, target, nickname) {
  if (target.profile?.iccid !== iccid) throw new Error('euicc_profile_identity_changed')
  const result = await go.mutateEuiccProfile(target.eid,iccid,action,profileRequest(action,target,nickname))
  if (!['refresh_pending','already_applied'].includes(result.outcome)) throw new Error(result.code || `euicc_profile_${result.outcome || 'unknown'}`)
  return result
}

async function inventory(reader, notifications) {
  const result = await go.euiccs()
  let entries = readerEuiccs(result.euiccs || [], reader)
  let observedAt = ''
  let readerRefreshed=false
  if(notifications && (!entries.length || entries.some(entry=>!entry.euicc.inventory_refresh))) {
    const [agentID,readerName]=JSON.parse(reader)
    const devices=(await go.devices()).devices || []
    const matches=devices.filter(device=>!device.stale&&!device.observed_only&&device.present===true&&device.go_device?.agent_id===agentID&&device.go_device?.reader?.reader_name===readerName)
    if(matches.length!==1 || !(matches[0].sim?.iccid || matches[0].go_device?.reader?.card_id))throw new Error('Update the Agent to refresh this eUICC inventory.')
    const refreshed=await go.readerReadback(matches[0])
    if(refreshed.scope)throw new Error('reader_readback_scope_mismatch')
    if(refreshed.state!=='applied'||refreshed.reader?.reader_name!==readerName)throw new Error(refreshed.error_code || 'reader_readback_unconfirmed')
    const fact=refreshed.reader
    const slots=fact.secure_elements?.length ? fact.secure_elements : fact.euicc ? [{euicc:fact.euicc}] : []
    entries=slots.map(slot=>({agent_id:agentID,reader_name:readerName,slot_id:slot.slot_id,slot_label:slot.label,euicc:slot.euicc}))
    readerRefreshed=true
  }
  if (!entries.length && !notifications) {
    const [agentID,readerName] = JSON.parse(reader)
    const snapshot = await go.devices()
    const remembered = snapshot.devices.find(device => device.observed_only && device.go_device?.agent_id === agentID && device.go_device?.reader?.reader_name === readerName)
    if (remembered) {
      const fact = remembered.go_device.reader
      const slots = fact.secure_elements?.length ? fact.secure_elements : fact.euicc ? [{euicc:fact.euicc}] : []
      entries = slots.map(slot => ({agent_id:agentID,reader_name:readerName,slot_id:slot.slot_id,slot_label:slot.label,
        euicc:{...slot.euicc,profile_management:false,profile_download:false,notification_inventory:false}}))
      observedAt = remembered.last_observed_at
    }
  }
  const ses = await Promise.all(entries.map(async entry => {
    let current=entry
    if(notifications && !readerRefreshed && entry.euicc.inventory_refresh) {
      const result=await go.refreshEuiccInventory(entry.euicc.eid)
      if(result.outcome!=='refreshed'||result.inventory?.eid!==entry.euicc.eid)throw new Error('euicc_refresh_unconfirmed')
      current={...entry,euicc:{...entry.euicc,...result.inventory}}
    }
    const se = secureElementView(current)
    if (notifications && current.euicc.notification_inventory) {
      try {
        const result = await go.euiccNotifications(se.eid)
        se.notifications = (result.entries || []).map(item => ({...item,seq:item.sequence_number,seqNumber:item.sequence_number,profileManagementOperation:item.event}))
        se.notifications_read = true
      } catch(error) {se.notification_error=error.message || 'Notification inventory unavailable'}
    } else if(notifications) {
      se.notification_error='Notification inventory unavailable'
    }
    return se
  }))
  return {ses,cached:!notifications,ts:notifications ? Date.now()/1000 : observedAt ? Date.parse(observedAt)/1000 : 0}
}

export function notificationEntries(target) {
  if (!target.eid || target.confirmed !== true) throw new Error('euicc_notification_confirmation_required')
  const entries = (target.notifications || []).filter(item => target.seq === undefined || item.sequence_number === target.seq)
  if (!entries.length) throw new Error('euicc_notification_identity_unavailable')
  if (entries.some(item => item.event === 'delete')) throw new Error('euicc_deletion_customization_deferred')
  return entries
}

export const esimAPI = {
  esimReplayNotification: async () => { throw new Error('euicc_deletion_customization_deferred') },
  stop: lineID => go.setLineRuntime(lineID,'stop'),
  async esimStatus() { const result = await go.euiccs(); return {available:(result.euiccs || []).length > 0} },
  esimChipCached: reader => inventory(reader,false),
  esimChip: reader => inventory(reader,true),
  esimEnable: (iccid,target) => mutate('enable',iccid,target),
  esimDisable: (iccid,target) => mutate('disable',iccid,target),
  esimNickname: (iccid,nickname,target) => mutate('nickname',iccid,target,nickname),
  esimDownload(body) {
    if (!body.eid || !body.operation_id || (body.imei && !/^\d{15}$/.test(body.imei))) throw new Error('euicc_download_identity_required')
    const code = body.activation_code || `LPA:1$${body.smdp || ''}$${body.matching_id || ''}`
    return go.startEuiccDownload(body.eid,{operation_id:body.operation_id,activation_code:code,imei:body.imei,confirmation_code:body.confirmation_code || '',retain_recovery_codes:body.retain_recovery_codes===true})
  },
  esimDownloadCancel: target => go.cancelEuiccDownload(target.eid,target.operation_id),
  async esimNotificationsProcess(target) {
    const entries = notificationEntries(target)
    for (const item of entries) await go.deliverEuiccNotification(target.eid,item.sequence_number,{
      confirmed:true,event:item.event,iccid:item.iccid || '',address:item.address,
    })
  },
  esimNotificationRemove(sequence, target) {
    const [item] = notificationEntries({...target,seq:sequence})
    if (target.receiver_acknowledged !== true) throw new Error('euicc_notification_acknowledgement_required')
    return go.removeEuiccNotification(target.eid,sequence,{confirmed:true,receiver_acknowledged:true,event:item.event,iccid:item.iccid || '',address:item.address})
  },
}
