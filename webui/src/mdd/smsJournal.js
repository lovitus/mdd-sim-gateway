// Same ownership/receipt rules as android-agent MessageJournal: this is not a send queue.
const PREFIX = 'mdd_sms_receipt_'
const scopePrefix = scope => {
  const clean = String(scope || '').trim()
  return clean ? `${PREFIX}${encodeURIComponent(clean)}:` : PREFIX
}
const key = (id, scope = '') => scopePrefix(scope) + encodeURIComponent(id)

export function smsOperations(storage, lineID, scope = '') {
  const cleanScope = String(scope || '').trim()
  const activePrefix = scopePrefix(cleanScope)
  if (!cleanScope) {
    const legacy = JSON.parse(storage.getItem(`mdd_sms_operation_${lineID}`) || 'null')
    if (legacy?.id && legacy.payload && !storage.getItem(key(legacy.id))) {
      storage.setItem(key(legacy.id), JSON.stringify({...legacy, lineID:String(lineID), state:'unknown', created:0}))
    }
    if (legacy?.id && storage.getItem(key(legacy.id))) storage.removeItem(`mdd_sms_operation_${lineID}`)
  }
  const records = []
  for (let i = 0; i < storage.length; i++) {
    const name = storage.key(i)
    if (!name?.startsWith(activePrefix)) continue
    if (!cleanScope && name.slice(PREFIX.length).includes(':')) continue
    const row = JSON.parse(storage.getItem(name))
    if (!row?.id || !row.payload || !row.lineID) throw new Error('Invalid stored SMS identity')
    if (!lineID || row.lineID === String(lineID)) records.push(row)
  }
  return records.sort((a,b) => b.created - a.created)
}

export function beginSMS(storage, lineID, payload, scope = '') {
  const records = smsOperations(storage, lineID, scope)
  if (records.length >= 128) {
    const resolved = records.findLast(row => row.state === 'submitted')
    if (!resolved) throw new Error('SMS receipt capacity reached; preserve unresolved records before continuing')
    storage.removeItem(key(resolved.id, scope))
  }
  const row = {id:crypto.randomUUID(), lineID:String(lineID), payload:{...payload}, state:'unknown', created:Date.now()}
  storage.setItem(key(row.id, scope), JSON.stringify(row))
  return row
}

export function discardSMS(storage, operation, scope = '') {
  if (!operation?.id) return
  storage.removeItem(key(operation.id, scope))
}

export function recordSMSResult(storage, operation, result, error = '', scope = '') {
  const row = JSON.parse(storage.getItem(key(operation.id, scope)) || 'null')
  if (!row || row.lineID !== operation.lineID || JSON.stringify(row.payload) !== JSON.stringify(operation.payload))
    throw new Error('Stored SMS owner changed')
  const confirmed = result?.message_id === row.id && (row.payload.transport === 'cellular'
    ? result.code === 'cellular_sms_submitted'
    : result.operation_id === row.id && result.accepted === true && result.code === 'sent')
  if (confirmed) row.state = 'submitted'
  // A late error cannot erase a confirmed receipt or another operation.
  if (error && row.state !== 'submitted') row.error = String(error)
  storage.setItem(key(row.id, scope), JSON.stringify(row))
  return row
}

export function replyLine(instances, conversation) {
  const cardID = String(conversation?.card_id || '').trim()
  const lineID = String(conversation?.line_id || '').trim()
  if (!cardID || !lineID) return null
  const expectedMode = String(conversation?.execution_mode || '').trim().toLowerCase()
  const matches = (instances || []).filter(line => {
    if (String(line?.id || '') !== lineID) return false
    if (String(line?.iccid || line?.card_id || '').trim() !== cardID) return false
    if (expectedMode && String(line?.execution_mode || 'core_managed').trim().toLowerCase() !== expectedMode) return false
    if (String(line?.presence_state || '').trim().toLowerCase() === 'conflict') return false
    return true
  })
  return matches.length === 1 ? matches[0] : null
}
