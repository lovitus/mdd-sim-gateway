import { dialogs } from '../../dialogs.js'
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { api } from '../api.js'
import DeletionNotifications from './DeletionNotifications.jsx'
import { esimReaders, relatedSIMReaders, downloadView, downloadFailureLabel, rememberDownload, rememberedDownload, downloadReceipts, cachedDownloadReceipt, downloadRejectedBeforeDispatch, profileInventoryAvailable } from '../esimAdapter.js'
import { useI18n } from '../i18n.jsx'
import { compactReaderName, euiccActiveProfileMeta, formatMiddleEllipsis } from '../linePresentation.js'
import { mergeReportedProfiles } from '../esimAdapter.js'
import { isHostOnlyLine, mapReaderCards } from '../../goV1Adapter.js'
import RichSelect from './RichSelect.jsx'

const DOWNLOAD_STEPS = [
  ['es10a_get_euicc_configured_addresses', 'Read default SM-DP+'],
  ['es10b_get_euicc_challenge_and_info', 'Get eUICC challenge'],
  ['es9p_initiate_authentication', 'Authenticate with SM-DP+'],
  ['es10b_authenticate_server', 'Authenticate server'],
  ['es9p_authenticate_client', 'Authenticate client'],
  ['es8p_metadata_parse', 'Profile preview'],
  ['es10b_prepare_download', 'Prepare download'],
  ['es9p_get_bound_profile_package', 'Fetch profile package'],
  ['es10b_load_bound_profile_package', 'Install on eUICC'],
]

/** Map lpac progress/error names onto the pipeline. Ignore cancel_session etc. */
function resolveDownloadStep(step) {
  const s = String(step || '')
  if (!s || s === 'started' || s === 'completed' || s === 'cancelling') return null
  // lpac may emit "es10b_load_bound_profile_package:result"
  const base = s.split(':')[0]
  const idx = DOWNLOAD_STEPS.findIndex(([k]) => k === s || k === base)
  return idx >= 0 ? DOWNLOAD_STEPS[idx][0] : null
}

function isNonEuiccError(msg) {
  const s = String(msg || '')
  return /euicc_init|does not appear to be an eUICC|not an eUICC|ordinary USIM/i.test(s)
}

/** An empty reader fails euicc_init exactly like an ordinary USIM does, so without this the
 * UI accuses a perfectly good eSIM of not being one — the modem's virtual reader is empty
 * whenever its SIM bridge is down. Check this first: lpac reports both symptoms at once. */
function isNoCardError(msg) {
  const s = String(msg || '')
  return /SCARD_E_NO_SMARTCARD|SCARD_W_REMOVED_CARD|no smart ?card|card (is )?(absent|removed|not present)|SCardConnect/i.test(s)
}

function copyText(text, showToast, t) {
  if (!text) return
  navigator.clipboard?.writeText(text).then(
    () => showToast?.(t('Copied')),
    () => showToast?.(t('Copy failed')),
  )
}

function parseActivationCode(raw) {
  let s = (raw || '').trim()
  if (!s) return null
  if (/^LPA:/i.test(s)) s = s.slice(4)
  const parts = s.split('$')
  if (parts.length < 3 || parts[0] !== '1') return null
  return {
    smdp: parts[1] || '',
    matching_id: parts[2] || '',
    confirmation_required: parts[4] === '1',
  }
}

/** Decode a QR code from an image file entirely in the browser — the image never leaves the
 * gateway UI. Photos need native resolution for small modules while huge screenshots decode
 * faster downscaled, so a few sizes are attempted. */
async function decodeQrImage(file) {
  const jsQR = (await import('jsqr')).default
  const bitmap = await createImageBitmap(file)
  try {
    for (const max of [1500, 800, 3000]) {
      const scale = Math.min(1, max / Math.max(bitmap.width, bitmap.height))
      const w = Math.max(1, Math.round(bitmap.width * scale))
      const h = Math.max(1, Math.round(bitmap.height * scale))
      const canvas = document.createElement('canvas')
      canvas.width = w
      canvas.height = h
      const ctx = canvas.getContext('2d', { willReadFrequently: true })
      ctx.drawImage(bitmap, 0, 0, w, h)
      const pixels = ctx.getImageData(0, 0, w, h)
      const hit = jsQR(pixels.data, w, h, { inversionAttempts: 'attemptBoth' })
      if (hit?.data?.trim()) return hit.data.trim()
      if (scale === 1) break // retrying identical dimensions cannot find more
    }
  } finally {
    bitmap.close?.()
  }
  return null
}

function StatePill({ state }) {
  const { t } = useI18n()
  const enabled = String(state || '').toLowerCase() === 'enabled'
  return (
    <span style={{
      fontSize: 11, fontWeight: 700, padding: '2px 8px', borderRadius: 999,
      background: enabled ? '#dcfce7' : 'var(--hover)',
      color: enabled ? '#166534' : 'var(--text-dim)',
    }}>
      {t(enabled ? 'Enabled' : 'Disabled')}
    </span>
  )
}

/** Match sigmo: nickname takes priority, else profileName. */
function profileDisplayName(p, fallback = 'Profile') {
  const nick = (p.profileNickname || '').trim()
  if (nick) return nick
  return (p.profileName || p.serviceProviderName || fallback).trim() || fallback
}

function RenameModal({ profile, busy, onClose, onSave }) {
  const { t } = useI18n()
  const [nick, setNick] = useState(() => profileDisplayName(profile))
  useEffect(() => {
    setNick(profileDisplayName(profile))
  }, [profile])
  if (!profile) return null
  return (
    <div style={{ position: 'fixed', inset: 0, background: '#0008', display: 'flex', alignItems: 'center', justifyContent: 'center', zIndex: 50 }}
      onClick={onClose}>
      <div className="card" style={{ width: 360, maxWidth: '92vw', padding: 20 }} onClick={(e) => e.stopPropagation()}>
        <div style={{ fontWeight: 700, fontSize: 16, marginBottom: 6 }}>{t('Rename')}</div>
        <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 14, wordBreak: 'break-all' }}>
          {profile.iccid}
        </div>
        <label style={{ display: 'block', marginBottom: 14 }}>
          <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 4 }}>{t('Nickname')}</div>
          <input
            autoFocus
            value={nick}
            onChange={(e) => setNick(e.target.value)}
            placeholder={t('Nickname')}
            style={{ width: '100%' }}
            onKeyDown={(e) => {
              if (e.key === 'Enter') onSave(nick.trim())
              if (e.key === 'Escape') onClose()
            }}
          />
        </label>
        <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end' }}>
          <button className="btn btn-ghost" onClick={onClose} disabled={busy}>{t('Cancel')}</button>
          <button className="btn btn-primary" disabled={busy} onClick={() => onSave(nick.trim())}>
            {t(busy ? 'Saving…' : 'Update')}
          </button>
        </div>
      </div>
    </div>
  )
}

function ReplayNotificationModal({ target, notification, busy, onClose, onConfirm }) {
  const { t, language } = useI18n()
  const [understood, setUnderstood] = useState(false)
  if (!notification) return null
  const isZh = language === 'zh'
  const seq = notification.seqNumber ?? notification.seq
  const op = notification.profileManagementOperation || notification.operation || 'delete'
  return (
    <div style={{ position: 'fixed', inset: 0, background: '#0008', display: 'flex', alignItems: 'center', justifyContent: 'center', zIndex: 60 }}
      onClick={onClose}>
      <div className="card" style={{ width: 440, maxWidth: '92vw', padding: 22, border: '1px solid #e11d48' }} onClick={(e) => e.stopPropagation()}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, color: '#e11d48', fontWeight: 700, fontSize: 16, marginBottom: 8 }}>
          <span>⚠️</span>
          <span>{isZh ? '重放删除/管理通知 (高风险操作)' : 'Replay Notification (High Risk)'}</span>
        </div>
        <div style={{ fontSize: 13, lineHeight: 1.5, color: 'var(--text-main)', marginBottom: 12 }}>
          {isZh ? (
            <>
              <p style={{ margin: '0 0 8px 0' }}>
                向运营商服务器 (SM-DP+/SM-DS) <strong>重放删除通知</strong>将正式确认此 eSIM Profile 已被移除。
              </p>
              <p style={{ margin: '0 0 8px 0', color: '#e11d48', fontWeight: 600 }}>
                警告：在网络中断或换机解绑失败时，这是释放名额的唯一手段。但一旦重放成功，运营商可能永久废弃并注销该卡，导致其无法再次使用！
              </p>
            </>
          ) : (
            <>
              <p style={{ margin: '0 0 8px 0' }}>
                Replaying this notification to SM-DP+/SM-DS will formally confirm to the carrier that this profile has been removed.
              </p>
              <p style={{ margin: '0 0 8px 0', color: '#e11d48', fontWeight: 600 }}>
                Warning: This is the definitive way to unbind in extreme network failure, but it may cause the carrier to permanently decommission this eSIM!
              </p>
            </>
          )}
        </div>
        <div style={{ background: 'var(--bg-subtle, #f4f4f5)', padding: '10px 12px', borderRadius: 8, fontSize: 12, marginBottom: 14, fontFamily: 'monospace' }}>
          <div>Seq: #{seq}</div>
          <div>Op: {op}</div>
          <div>ICCID: {notification.iccid || '—'}</div>
        </div>
        <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, marginBottom: 16, cursor: 'pointer' }}>
          <input type="checkbox" checked={understood} onChange={(e) => setUnderstood(e.target.checked)} />
          <span style={{ fontWeight: 600 }}>{isZh ? '我已知晓风险并确认重放通知' : 'I understand the risks and confirm replay'}</span>
        </label>
        <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end' }}>
          <button className="btn btn-ghost" onClick={onClose} disabled={busy}>{t('Cancel')}</button>
          <button className="btn btn-danger" disabled={busy || !understood} onClick={onConfirm} style={{ background: '#e11d48', color: '#fff' }}>
            {busy ? (isZh ? '重放中…' : 'Replaying…') : (isZh ? '确认重放' : 'Confirm Replay')}
          </button>
        </div>
      </div>
    </div>
  )
}


function ProgressBar({ step, done, error }) {
  const { t } = useI18n()
  const resolved = resolveDownloadStep(step)
  const idx = resolved ? DOWNLOAD_STEPS.findIndex(([k]) => k === resolved) : -1
  // Unknown steps (cancel_session, started) must NOT fall back to index 0 — that looked like a jump to step 1.
  const cur = done ? DOWNLOAD_STEPS.length : (idx >= 0 ? idx : (step === 'started' ? 0 : -1))
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
      {DOWNLOAD_STEPS.map(([k, label], i) => {
        const finished = done || (cur >= 0 && i < cur)
        const active = !done && !error && cur >= 0 && i === cur
        const failed = !!error && cur >= 0 && i === cur
        const color = failed ? '#ef4444' : finished ? '#22c55e' : active ? '#eab308' : 'var(--border-strong)'
        return (
          <div key={k} style={{ display: 'flex', alignItems: 'center', gap: 10, fontSize: 13 }}>
            <span style={{
              width: 18, height: 18, borderRadius: 999, background: color,
              color: '#fff', display: 'inline-flex', alignItems: 'center', justifyContent: 'center',
              fontSize: 11, fontWeight: 700, flexShrink: 0,
            }}>
              {finished ? '✓' : failed ? '!' : active ? '…' : i + 1}
            </span>
            <span style={{ color: finished || active || failed ? 'var(--text)' : 'var(--text-mute)', fontWeight: active || failed ? 700 : 500 }}>
              {t(label)}
            </span>
          </div>
        )
      })}
    </div>
  )
}

function formatBytes(bytes) {
  if (bytes == null || Number.isNaN(Number(bytes))) return '—'
  const n = Number(bytes)
  if (n === 0) return '0 B'
  const k = 1024
  const sizes = ['B', 'KiB', 'MiB', 'GiB']
  const i = Math.min(sizes.length - 1, Math.floor(Math.log(n) / Math.log(k)))
  return `${Math.round((n / k ** i) * 100) / 100} ${sizes[i]}`
}

function seTarget(reader, se, profile) {
  return {
    reader,
    eid:se?.eid,
    profile,
    notifications:se?.notifications || [],
    se_id: se?.id || se?.seId,
    aid: se?.aid || undefined,
  }
}

function DownloadModal({ reader, ses, imeiDefault, onClose, onStarted, showToast }) {
  const { t } = useI18n()
  const dual = (ses || []).length > 1
  const [mode, setMode] = useState('code') // code | manual
  const [activation, setActivation] = useState('')
  const [smdp, setSmdp] = useState('')
  const [matchingId, setMatchingId] = useState('')
  const [confirmation, setConfirmation] = useState('')
  const [retainRecoveryCodes,setRetainRecoveryCodes]=useState(false)
  const [imei, setImei] = useState(imeiDefault || '')
  const [seId, setSeId] = useState(dual ? '' : (ses?.[0]?.id || 'default'))
  const downloadSE = (ses || []).find(se => se.id === (seId || ses?.[0]?.id))
  const downloadAvailable = downloadSE?.capabilities?.profile_download === true
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [qrBusy, setQrBusy] = useState(false)
  const operation = useRef(crypto.randomUUID())
  const submitting = useRef(false)
  const fileInput = useRef(null)
  const draft = JSON.stringify([reader,seId,imei,confirmation,retainRecoveryCodes,mode,activation,smdp,matchingId])
  const currentDraft = useRef(draft)
  currentDraft.current = draft
  const mounted = useRef(true)
  useEffect(()=>{mounted.current=true;return()=>{mounted.current=false}},[])

  useEffect(() => {
    const parsed = parseActivationCode(activation)
    if (parsed) {
      setSmdp(parsed.smdp)
      setMatchingId(parsed.matching_id)
    }
  }, [activation])

  const readQr = async (file) => {
    if (!file || qrBusy) return
    setErr('')
    setQrBusy(true)
    try {
      const text = await decodeQrImage(file)
      if (!text) {
        setErr(t('No QR code found in the image.'))
        return
      }
      if (!parseActivationCode(text)) {
        setErr(t('The QR code is not an eSIM activation code: {text}', { text: text.slice(0, 80) }))
        return
      }
      setMode('code')
      setActivation(text)
      showToast?.(t('Activation code recognized'))
    } catch {
      setErr(t('Could not read that image.'))
    } finally {
      setQrBusy(false)
    }
  }
  const readQrRef = useRef(readQr)
  readQrRef.current = readQr

  useEffect(() => { // a pasted screenshot anywhere in the dialog counts as a QR upload
    const onPaste = (e) => {
      const item = Array.from(e.clipboardData?.items || []).find((i) => i.type.startsWith('image/'))
      if (item) {
        e.preventDefault()
        readQrRef.current(item.getAsFile())
      }
    }
    window.addEventListener('paste', onPaste)
    return () => window.removeEventListener('paste', onPaste)
  }, [])

  const submit = async () => {
    if (submitting.current) return
    setErr('')
    if (dual && !seId) return setErr(t('Select which eUICC (SE) to install onto.'))
    if (!downloadAvailable) return setErr(t('Unavailable'))
    const body = {
      reader,
      eid:(ses || []).find(se => se.id === (seId || ses?.[0]?.id))?.eid,
      operation_id:operation.current,
      se_id: seId || ses?.[0]?.id || 'default',
      imei: imei.trim() || undefined,
      confirmation_code: confirmation.trim() || undefined,
      retain_recovery_codes:retainRecoveryCodes,
    }
    if (!body.eid || (body.imei && !/^\d{15}$/.test(body.imei))) return setErr(t('A valid EID is required; IMEI must be 15 digits when provided.'))
    if (mode === 'code') {
      if (!parseActivationCode(activation)) return setErr(t('Paste an activation code (LPA:1$…).'))
      body.activation_code = activation.trim()
    } else {
      if (!smdp.trim()) return setErr(t('SM-DP+ address is required.'))
      body.smdp = smdp.trim()
      body.matching_id = matchingId.trim() || undefined
    }
    submitting.current = true; setBusy(true)
    let attempted = false
    try {
      const unresolved = downloadReceipts().filter(record=>record.eid===body.eid && !record.rejected && !downloadView(record.job).certain)
      const warning = unresolved.length ? t('Earlier downloads on this EID have unknown results and may already be installed. This is a separate attempt with a new operation ID; the earlier records will be retained.')+'\n' : ''
      if (!(await dialogs.confirm(`${warning}${t('Start this one-time profile download on the exact EID? It will not be retried automatically.')}\nEID: ${body.eid}`))) return
      if (!mounted.current || currentDraft.current!==draft) return
      rememberDownload(reader,body)
      onStarted?.({reader:body.reader,eid:body.eid,operation_id:body.operation_id,job:null},true)
      attempted = true
      const result = await api.esimDownload(body)
      onStarted?.({reader:body.reader,eid:body.eid,operation_id:body.operation_id,job:result.job})
      if(mounted.current)onClose()
    } catch (e) {
      if(mounted.current)setErr(e.message)
      if(attempted){
        if(downloadRejectedBeforeDispatch(e)){
          rememberDownload(reader,{...body,rejected:true})
          onStarted?.({reader:body.reader,eid:body.eid,operation_id:body.operation_id,rejected:true,submit_error:e.message})
        }else{
          onStarted?.({reader:body.reader,eid:body.eid,operation_id:body.operation_id,job:null,submit_error:e.message})
          if(mounted.current)onClose()
        }
      }
    } finally {
      submitting.current = false
      if(mounted.current)setBusy(false)
    }
  }

  return (
    <div style={{ position: 'fixed', inset: 0, background: '#0008', display: 'flex', alignItems: 'center', justifyContent: 'center', zIndex: 50 }}
      onClick={onClose}>
      <div className="card" role="dialog" aria-modal="true" aria-labelledby="esim-download-title" style={{ width: 480, maxWidth: '92vw', maxHeight: 'calc(100dvh - 32px)', overflowY: 'auto', padding: 20 }} onClick={(e) => e.stopPropagation()}
        onDragOver={(e) => e.preventDefault()}
        onDrop={(e) => { e.preventDefault(); const f = e.dataTransfer?.files?.[0]; if (f?.type?.startsWith('image/')) readQr(f) }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 12 }}>
          <h2 id="esim-download-title" style={{ margin: 0, fontSize: 18 }}>{t('Download eSIM')}</h2>
          <button className="btn btn-ghost" aria-label={t('Cancel')} onClick={onClose}>✕</button>
        </div>
        {dual && (
          <div style={{ marginBottom: 14 }}>
            <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 6 }}>eUICC</div>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              {(ses || []).map((se, i) => {
                const selected = seId === se.id
                return (
                  <button
                    key={se.id}
                    type="button"
                    onClick={() => setSeId(se.id)}
                    style={{
                      display: 'block', width: '100%', textAlign: 'left', cursor: 'pointer',
                      border: `1px solid ${selected ? 'var(--primary)' : 'var(--border)'}`,
                      borderRadius: 10, padding: '8px 10px',
                      background: selected ? 'color-mix(in srgb, var(--primary) 8%, var(--panel))' : 'transparent',
                      color: 'inherit', font: 'inherit',
                    }}
                  >
                    <span style={{ display: 'block', fontFamily: 'ui-monospace, monospace', fontSize: 12, wordBreak: 'break-all' }}>
                      {se.eid || `SE${i + 1} (${t('no EID')})`}
                    </span>
                    <span style={{ display: 'block', fontSize: 12, color: 'var(--text-mute)', marginTop: 2 }}>
                      {se.label || `SE${i + 1}`} · {t('Storage remaining')} {formatBytes(se.freeSpace)}
                    </span>
                  </button>
                )
              })}
            </div>
          </div>
        )}
        <div style={{ display: 'flex', gap: 8, marginBottom: 12 }}>
          {[['code', 'Activation code'], ['manual', 'Manual']].map(([k, label]) => (
            <button key={k} className="btn" onClick={() => setMode(k)}
              style={{ background: mode === k ? 'var(--primary)' : 'var(--hover)', color: mode === k ? '#fff' : 'var(--text-soft)' }}>
              {t(label)}
            </button>
          ))}
        </div>
        {mode === 'code' ? (
          <>
            <label style={{ display: 'block', marginBottom: 6 }}>
              <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 4 }}>{t('LPA activation code')}</div>
              <textarea value={activation} onChange={(e) => setActivation(e.target.value)} rows={3}
                placeholder="LPA:1$smdp.example.com$MATCHING-ID"
                style={{ width: '100%', resize: 'vertical' }} />
            </label>
            <div style={{ display: 'flex', alignItems: 'center', gap: 10, marginBottom: 12, flexWrap: 'wrap' }}>
              <input ref={fileInput} type="file" accept="image/*" style={{ display: 'none' }}
                onChange={(e) => { readQr(e.target.files?.[0]); e.target.value = '' }} />
              <button type="button" className="btn btn-ghost" disabled={qrBusy} onClick={() => fileInput.current?.click()}>
                {t(qrBusy ? 'Reading QR…' : 'Upload QR image')}
              </button>
              <span style={{ fontSize: 12, color: 'var(--text-mute)' }}>{t('or paste / drop a QR screenshot into this dialog')}</span>
            </div>
          </>
        ) : (
          <>
            <label style={{ display: 'block', marginBottom: 10 }}>
              <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 4 }}>SM-DP+</div>
              <input value={smdp} onChange={(e) => setSmdp(e.target.value)} placeholder="smdp.example.com" style={{ width: '100%' }} />
            </label>
            <label style={{ display: 'block', marginBottom: 10 }}>
              <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 4 }}>{t('Matching ID')}</div>
              <input value={matchingId} onChange={(e) => setMatchingId(e.target.value)} style={{ width: '100%' }} />
            </label>
          </>
        )}
        <label style={{ display: 'block', marginBottom: 10 }}>
          <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 4 }}>{t('Confirmation code (optional)')}</div>
          <input type="password" autoComplete="off" value={confirmation} onChange={(e) => setConfirmation(e.target.value)} style={{ width: '100%' }} />
        </label>
        <label style={{ display: 'block', marginBottom: 10 }}>
          <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 4 }}>
            IMEI {t(imeiDefault ? '(from matched line — editable)' : '(optional)')}
          </div>
          <input value={imei} onChange={(e) => setImei(e.target.value)} placeholder={t('15-digit IMEI')} style={{ width: '100%' }} />
        </label>
        <label style={{display:'flex',gap:8,alignItems:'flex-start',marginBottom:12}}><input type="checkbox" checked={retainRecoveryCodes} onChange={e=>setRetainRecoveryCodes(e.target.checked)}/><span>保留下载恢复码（服务端受限存储，系统备份将包含这些敏感资料）</span></label>
        {err && <div style={{ color: '#ef4444', fontSize: 13, marginBottom: 10 }}>{err}</div>}
        <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end' }}>
          <button className="btn btn-ghost" onClick={onClose}>{t('Cancel')}</button>
          <button className="btn btn-primary" disabled={busy || !downloadAvailable || (dual && !seId) || (imei.trim() !== '' && !/^\d{15}$/.test(imei.trim())) || (mode === 'code' ? !parseActivationCode(activation) : !smdp.trim())} onClick={submit}>
            {t(busy ? 'Starting…' : 'Download')}
          </button>
        </div>
      </div>
    </div>
  )
}

function instanceForCard(card, instances) {
  if (!card) return null
  if (card.matched != null) {
    const byId = instances.find((i) => String(i.id) === String(card.matched))
    if (byId) return byId
  }
  if (card.iccid) {
    return instances.find((i) => i.iccid && i.iccid === card.iccid) || null
  }
  return null
}

function isLineRunning(inst) {
  return inst?.operations?.vowifi_call?.ready === true || inst?.operations?.vowifi_sms?.ready === true
}

export default function Esim({ cards, instances, refresh, subscribe, showToast }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [euiccInventory, setEuiccInventory] = useState([])
  const reloadEuiccInventory = useCallback(() => {
    api.euiccs().then((r) => setEuiccInventory(r?.euiccs || [])).catch(() => {})
  }, [])
  useEffect(() => { reloadEuiccInventory() }, [reloadEuiccInventory, cards])
  const hostOnlyIccids = useMemo(() => new Set(
    (instances || [])
      .filter(inst => isHostOnlyLine(inst))
      .map(inst => String(inst.iccid || inst.card_id || '').trim())
      .filter(Boolean),
  ), [instances])
  const mergedCards = useMemo(() => {
    const base = [...(cards || [])]
    const seenEIDs = new Set()
    for (const c of base) {
      if (c?.eid) seenEIDs.add(c.eid)
      for (const s of c?.secure_elements || []) {
        if (s?.euicc?.eid) seenEIDs.add(s.euicc.eid)
      }
    }
    const extra = euiccInventory.length
      ? mapReaderCards([], euiccInventory).filter(c => c.eid && !seenEIDs.has(c.eid))
      : []
    const combined = extra.length ? [...base, ...extra] : base
    return combined.filter(c => {
      const bound = instanceForCard(c, instances || [])
      if (isHostOnlyLine(bound)) return false
      if (c?.iccid && hostOnlyIccids.has(String(c.iccid).trim())) return false
      return true
    })
  }, [cards, euiccInventory, instances, hostOnlyIccids])
  const readers = useMemo(() => esimReaders(mergedCards), [mergedCards])
  const [reader, setReader] = useState(() => readers[0]?.name || '')
  const [status, setStatus] = useState(null)
  const [ses, setSes] = useState([])
  const [meta, setMeta] = useState({ imei: '' })
  const [loaded, setLoaded] = useState(false)
  const [emptyReason, setEmptyReason] = useState('not-euicc') // why no chip was found
  const [cachedAt, setCachedAt] = useState(0)
  const [loading, setLoading] = useState(false)
  const [err, setErr] = useState('')
  const [showDl, setShowDl] = useState(false)
  const [dl, setDl] = useState(null) // {step, event, metadata, error, done}
  const [downloadReceipt, setDownloadReceipt] = useState(null)
  const [receipts, setReceipts] = useState([])
  const receiptRef = useRef(null)
  const displayOperation = useRef('')
  const activeEIDs = useRef(new Set())
  activeEIDs.current = new Set(ses.map(se=>se.eid).filter(Boolean))
  const applyDownload = useCallback((receipt,claim=false) => {
    let saved
    try {
      saved=rememberDownload(receipt.reader,receipt)
      setReceipts(downloadReceipts())
    } catch(error) { if(claim || displayOperation.current===`${receipt.eid}:${receipt.operation_id}`)setErr(error.message); return }
    if(receipt.reader && receipt.reader!==activeReader.current) return
    if(!activeEIDs.current.has(receipt.eid)) return
    const key=`${receipt.eid}:${receipt.operation_id}`
    if(claim)displayOperation.current=key
    if(displayOperation.current!==key)return
    receipt={...receipt,job:saved.job}
    if(receipt.rejected){receiptRef.current=null;setDownloadReceipt(null);setDl(null);setErr(receipt.submit_error);return}
    receiptRef.current = receipt; setDownloadReceipt(receipt); setDl(downloadView(receipt.job))
    if(receipt.submit_error) setErr(receipt.submit_error)
  }, [])
  const [renameTarget, setRenameTarget] = useState(null) // { se, profile }
  const [replayTarget, setReplayTarget] = useState(null) // { se, notification }
  const [busyOp, setBusyOp] = useState('')
  const [deletionRefresh,setDeletionRefresh]=useState(0)
  const operationBusy = useRef(false)
  const activeReader = useRef(reader)
  const readGeneration = useRef(0)
  activeReader.current = reader

  useEffect(()=>{
    try { rememberedDownload(reader); setReceipts(downloadReceipts()) }
    catch(error) { setErr(error.message) }
  },[reader])


  useEffect(() => {
    if (!reader && readers[0]) setReader(readers[0].name)
    if (reader && !readers.find((c) => c.name === reader) && readers[0]) setReader(readers[0].name)
  }, [readers, reader])

  const selectedCard = readers.find((c) => c.name === reader)
  const reportedProfiles = JSON.stringify([selectedCard?.present,selectedCard?.stale,selectedCard?.euicc,selectedCard?.secure_elements])
  useEffect(()=>{setSes(previous=>mergeReportedProfiles(previous,selectedCard))},[reportedProfiles])
  const readerOnline = selectedCard?.present === true && !selectedCard?.stale
  const relatedReaders = relatedSIMReaders(selectedCard, readers)
  const currentLocations = relatedReaders.filter(card=>card.online)
  const historicalInventories = relatedReaders.filter(card=>!card.online && (card.euicc || card.secure_elements?.length))
  const reportedEuicc = selectedCard?.euicc || selectedCard?.secure_elements?.some(slot=>slot.euicc)
  const matchedInst = useMemo(
    () => instanceForCard(selectedCard, instances),
    [selectedCard, instances],
  )
  const hostOnlyCard = isHostOnlyLine(matchedInst) || Boolean(selectedCard?.iccid && hostOnlyIccids.has(String(selectedCard.iccid).trim()))
  const lineRunning = readerOnline && isLineRunning(matchedInst)
  const imeiDefault = meta.imei || matchedInst?.imei || ''
  const dual = ses.length > 1
  const profiles = useMemo(
    () => ses.flatMap((se) => se.profiles || []),
    [ses],
  )
  const notifications = useMemo(
    () => ses.flatMap((se) => se.notifications || []).filter(note=>note.event!=='delete'),
    [ses],
  )
  const hasEuicc = ses.some((se) => se.eid || se.chip || (se.profiles || []).length)
  const profilesAvailable = profileInventoryAvailable(ses)

  // Read authenticated inventory, not a claim about local lpac installation.
  useEffect(() => {
    let cancelled = false
    api.esimStatus().then((st) => {
      if (!cancelled) setStatus(st)
    }).catch(() => {
      if (!cancelled) setStatus({ available: false })
    })
    return () => { cancelled = true }
  }, [])

  useEffect(() => {
    ++readGeneration.current
    setSes([])
    setLoading(false)
    setMeta({ imei: '' })
    setLoaded(false)
    setCachedAt(0)
    setErr('')
    setDl(null)
    displayOperation.current=''
    setShowDl(false)
    setDownloadReceipt(null); receiptRef.current = null
    setRenameTarget(null)
    setReplayTarget(null)
  }, [reader, selectedCard?.iccid, selectedCard?.session_generation])

  // Without a fresh read, show the gateway's persisted last read for this card (matched
  // server-side by the inserted card's ICCID) so switching profiles does not force a
  // stop-line read first — and the cache works from any browser.
  useEffect(() => {
    if (loaded || loading || ses.length || !reader) return
    let cancelled = false
    const generation = readGeneration.current
    api.esimChipCached(reader).then((r) => {
      if (cancelled || readGeneration.current !== generation || !r?.cached) return
      activeEIDs.current = new Set((r.ses || []).map(se=>se.eid).filter(Boolean))
      setSes(r.ses || [])
      setMeta({ imei: r.imei || '' })
      setCachedAt((r.ts || 0) * 1000)
      const download = cachedDownloadReceipt(r.ses || [],rememberedDownload(reader))
      if (download) applyDownload({...download,reader},true)
    }).catch(error => {
      if (!cancelled && readGeneration.current === generation) {
        setErr(error.message || t('eUICC load failed'))
        setLoaded(true)
      }
    })
    return () => { cancelled = true }
  }, [loaded, loading, ses.length, reader, selectedCard?.iccid, selectedCard?.session_generation, t])

  const loadAll = useCallback(async (cached = false) => {
    if (!reader || activeReader.current !== reader) return
    const generation = ++readGeneration.current
    const current = () => activeReader.current === reader && readGeneration.current === generation
    setLoading(true)
    setErr('')
    try {
      const st = await api.esimStatus()
      if (!current()) return
      setStatus(st)
      // One call loads every SE (chip + profiles + notifications).
      const c = await (cached ? api.esimChipCached(reader) : api.esimChip(reader))
      if (!current()) return
      const list = c.ses || []
      if(list.length)setStatus({...st,available:true})
      setSes(list)
      setMeta({ imei: c.imei || '' })
      const seErr = list.map((s) => s.error).filter(Boolean)
      setEmptyReason(seErr.some((m) => isNoCardError(m)) ? 'no-card' : 'not-euicc')
      if (!list.length) {
        setErr('')
      } else if (list.every((s) => s.error) && seErr.every((m) => isNonEuiccError(m))) {
        setErr('')
      } else if (list.every((s) => s.error)) {
        setErr(seErr[0] || t('eUICC load failed'))
      } else {
        setErr('')
      }
      setLoaded(true)
      setCachedAt(cached ? (c.ts || 0) * 1000 : 0)
    } catch (e) {
      if (!current()) return
      // Non-eUICC cards surface as a calm empty state, not a red error banner.
      setEmptyReason(isNoCardError(e.message) ? 'no-card' : 'not-euicc')
      setErr(isNonEuiccError(e.message) || isNoCardError(e.message) ? '' : t(e.message))
      if(isNonEuiccError(e.message) || isNoCardError(e.message)) {setSes([]);setMeta({imei:''})}
      setLoaded(true)
    } finally {
      if (current()) setLoading(false)
    }
  }, [reader, t])

  const switchProfile = async (profile, se) => {
    if (hostOnlyCard) { setErr(t('This card is managed exclusively by its hosting Agent (host_only).')); return }
    if ((profile.profileNickname || '').includes('[MDD-DELETED]')) { setErr('请先手动重命名，删除 [MDD-DELETED] 标识；系统不会自动移除标识或启用。'); return }
    if (!readerOnline) { setErr(t('Snapshot unavailable')); return }
    if (operationBusy.current || !(await dialogs.confirm(t('Enable profile {name} on EID {eid}?', {name:profileDisplayName(profile),eid:se.eid})))) return
    operationBusy.current = true
    setBusyOp('Enable'); setErr('')
    const generation = readGeneration.current
    const current = () => activeReader.current === reader && readGeneration.current === generation
    try {
      const result = await api.esimEnable(profile.iccid, seTarget(reader,se,profile))
      showToast?.(result.outcome)
      if (current()) await loadAll(true)
      await refresh?.()
    } catch (error) { showToast?.(error.message); if (current()) setErr(error.message) }
    finally { operationBusy.current = false; setBusyOp('') }
  }
  const requestLoad = useCallback(async () => {
    if (!reader || loading || busyOp || hostOnlyCard) return
    await loadAll()
  }, [reader, loading, busyOp, hostOnlyCard, loadAll])
  const requestDownload = useCallback(() => {
    if (reader && !busyOp && !hostOnlyCard) { displayOperation.current=''; setShowDl(true) }
  }, [reader, busyOp, hostOnlyCard])
  useEffect(() => {
    const receipt = receiptRef.current
    if (!receipt || downloadView(receipt.job).terminal) return
    let stopped = false, timer, delay = 30000
    const deadline = Date.now() + 600000
    const check = async () => {
      if (stopped || downloadView(receiptRef.current?.job).terminal) return
      try {
        const result = await api.euiccDownloadStatus(receipt.eid, receipt.operation_id)
        if (stopped) return
        applyDownload({...receipt,job:result.job})
        if (downloadView(result.job).terminal) {
          if (result.job.state === 'completed') { await loadAll(); await refresh?.() }
          return
        }
      } catch (error) {
        if (!stopped) setErr(error.message)
      }
      if (!stopped && Date.now() + delay < deadline) {
        delay = Math.min(240000, delay * 2)
        timer = setTimeout(check, Math.min(delay, deadline - Date.now()))
      } else if (!stopped) setErr(t('Download observation timed out; the operation was not restarted.'))
    }
    timer = setTimeout(check, delay)
    return () => { stopped = true; clearTimeout(timer) }
  }, [downloadReceipt?.eid, downloadReceipt?.operation_id, applyDownload, loadAll, refresh, t])
  const stopLine = async () => {
    if (!readerOnline || !matchedInst) return
    setBusyOp('stop')
    try {
      await api.stop(matchedInst.id)
      showToast?.(t('Line {id} stopped', { id: matchedInst.id }))
      await refresh?.()
    } catch (e) {
      showToast?.(e.message)
    }
    setBusyOp('')
  }

  const runProfileOp = async (label, fn) => {
    if (hostOnlyCard) { setErr(t('This card is managed exclusively by its hosting Agent (host_only).')); return }
    if (!readerOnline) { setErr(t('Snapshot unavailable')); return }
    if (operationBusy.current) return
    operationBusy.current = true
    setBusyOp(label)
    const generation = readGeneration.current
    const current = () => activeReader.current === reader && readGeneration.current === generation
    try {
      const result = await fn()
      showToast?.(label==='Delete'?'卡内删除已执行；请检查通知送达状态。':result?.outcome || t('{action} OK', { action: t(label) }))
      if (current()) await loadAll(label === 'Nickname' || label === 'Disable' || label === 'Soft delete' || label === 'Delete')
      await refresh?.()
    } catch (e) {
      showToast?.(e.message)
      if (current()) setErr(e.message)
    }
    setBusyOp('')
    operationBusy.current = false
  }

  const downloadHistory=receipts.length>0 && <section aria-label={t('Download history')}>
    <h3>{t('Download history')}</h3>
    {receipts.map(receipt=><div key={`${receipt.eid}:${receipt.operation_id}`} style={{padding:'10px 0',borderBottom:'1px solid var(--border)',overflowWrap:'anywhere'}}>
      <div>EID: {receipt.eid}</div>
      <div>{receipt.operation_id} · {t(receipt.rejected?'Rejected':!receipt.job || receipt.job.state==='uncertain'?'Download result unknown':receipt.job.state)}</div>
      <button className="btn btn-ghost" disabled={!!busyOp || receipt.rejected} onClick={async()=>{
        if(operationBusy.current)return
        operationBusy.current=true;setBusyOp('Download status')
        try {
          const result=await api.euiccDownloadStatus(receipt.eid,receipt.operation_id)
          applyDownload({...receipt,job:result.job})
        } catch(error){showToast?.(error.message);setErr(error.message)}
        finally {operationBusy.current=false;setBusyOp('')}
      }}>{t('Read original operation')}</button>
    </div>)}
  </section>
  const dismissDownload=()=>{displayOperation.current='';setDl(null)}

  if (!readers.length) {
    return (
      <>
      <div className="card" style={{ padding: 24, color: 'var(--text-dim)' }}>
        {t('No SIM present. Insert an eUICC into a PC/SC reader to manage profiles.')}
      </div>
      {err && <div role="alert">{err}</div>}
      {downloadHistory}
      </>
    )
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div style={{ display: 'flex', gap: 12, alignItems: 'center', flexWrap: 'wrap' }}>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8, fontWeight: 600, flex: '1 1 320px', maxWidth: 640, minWidth: 0 }}>
          <span style={{ fontSize: 12, color: 'var(--text-dim)', whiteSpace: 'nowrap' }}>{t('Reader')}</span>
          <RichSelect
            ariaLabel={t('Reader')}
            value={reader || readers[0]?.name || ''}
            onChange={val => setReader(val)}
            style={{ flex: 1, minWidth: 220, maxWidth: '100%' }}
            options={[true, false].flatMap(online => readers.filter(card => card.online === online).map(c => {
              const bound = instanceForCard(c, instances)
              const profileMeta = euiccActiveProfileMeta(c, c.iccid)
              const slotNum = c.index ?? c.vpcd_slot
              const slotTag = slotNum != null ? `#${slotNum}` : ''
              const readerLabel = compactReaderName(c.displayName || c.name)
              const simAlias = bound?.name || profileMeta.nickname || profileMeta.profileName || ''
              const phone = bound?.msisdn || (Array.isArray(c.sim?.msisdns) ? (c.sim.msisdns.find(Boolean) || '') : '')
              const eid = c.eid || c.euicc?.eid || c.secure_elements?.[0]?.euicc?.eid || ''
              return {
                value: c.name,
                group: t(online ? 'Connected readers' : 'Previous reader snapshots'),
                title: simAlias ? `${simAlias} · ${readerLabel}` : `${slotTag ? `${slotTag} ` : ''}${readerLabel}`,
                phone,
                iccid: c.iccid || '',
                status: t(online ? 'Online' : 'Historical record'),
                statusTone: online ? 'ready' : 'muted',
                badges: [
                  slotTag && simAlias ? `${slotTag} ${readerLabel}` : '',
                  c.usb_port_path || '',
                  c.presence_state === 'migrated' && c.previous_agent_id ? (isZh ? `已迁移自 ${c.previous_agent_id}` : `Migrated from ${c.previous_agent_id}`) : '',
                  profileMeta.providerName || '',
                  eid ? `EID ${formatMiddleEllipsis(eid, 6, 4)}` : '',
                  c.agent_id || '',
                ].filter(Boolean),
                keywords: [c.name, c.displayName, simAlias, phone, c.iccid, eid, c.agent_id, profileMeta.providerName].filter(Boolean),
              }
            }))}
          />
        </div>
        <button className="btn btn-ghost" onClick={requestLoad} disabled={!readerOnline || loading || !!busyOp}>
          {t(loading ? 'Loading…' : 'Load')}
        </button>
        <button className="btn btn-primary" onClick={requestDownload}
          disabled={!readerOnline || !status?.available || !hasEuicc || !ses.some(se => se.capabilities?.profile_download === true) || !!busyOp || !!dl && !dl.done && !dl.error}
          title={!hasEuicc ? t('Read this eSIM once before downloading a new one.') : ''}>
          {t('Download eSIM')}
        </button>
        {status?.available && !hasEuicc && <span style={{ fontSize: 12, color: 'var(--text-mute)' }}>{t('Read this eSIM once before downloading a new one.')}</span>}
      </div>

      {!readerOnline && (
        <div role="status" style={{ padding: 14, color: 'var(--text-dim)', borderLeft: '3px solid var(--border)' }}>
          <strong>{t('Reader/profile history: read-only')}</strong>
          <div>{t('Cached profiles do not establish current card location or state. Chip deletion records below are independent: recovery checks the current EID connection; confirmed replay contacts the operator.')}</div>
          {selectedCard?.last_observed_at && <div>{t('Last observed: {time}', {time:new Date(selectedCard.last_observed_at).toLocaleString()})}</div>}
          {currentLocations.map(current=><div key={current.name} style={{marginTop:8}}>
            {t('This SIM is currently connected on {agent}: {reader}.', {agent:current.agent_id,reader:current.displayName})}{' '}
            <button className="btn btn-ghost" onClick={()=>setReader(current.name)}>{t('Open current connection')}</button>
          </div>)}
          {!currentLocations.length && <div>{t('No current connection for this SIM is confirmed.')}</div>}
          {(selectedCard?.eid || ses[0]?.eid) && (
            <div style={{ marginTop: 10 }}>
              <button className="btn btn-ghost" disabled={!!busyOp} onClick={async () => {
                const targetEID = selectedCard?.eid || ses[0]?.eid
                if (!targetEID) return
                const msg = isZh
                  ? `确认将离线 eUICC 芯片 (${formatMiddleEllipsis(targetEID, 8, 6)}) 标记为“已确认移除”？\n芯片备注、历史快照与删除通知归档均保留，重新插入任意节点后自动恢复显示。`
                  : `Confirm removal of offline eUICC chip (${formatMiddleEllipsis(targetEID, 8, 6)})?\nIts label, snapshot, and deletion records are preserved; re-inserting it on any Agent automatically restores it.`
                if (!(await dialogs.confirm(msg))) return
                try {
                  await api.mutateResourceLifecycle('euiccs', targetEID, { action: 'confirm_remove' })
                  showToast?.(isZh ? '已标记离线 eUICC 为确认移除并隐藏' : 'Offline eUICC marked as confirmed removed')
                  reloadEuiccInventory()
                  await refresh?.()
                } catch (e) { showToast?.(`${t('Error')}: ${e.message}`) }
              }}>
                {isZh ? '确认移除该离线芯片' : 'Confirm removal of offline chip'}
              </button>
            </div>
          )}
        </div>
      )}

      {readerOnline && !reportedEuicc && (
        <div role="status" style={{ padding: 14, color: 'var(--text-dim)', borderLeft: '3px solid var(--border)' }}>
          {t('SIM connected; this Agent has not reported eUICC management information. Profile management is not confirmed.')}
          {historicalInventories.map(previous=><div key={previous.name} style={{marginTop:8}}>
            {t('Historical eSIM information for this SIM: {agent}.', {agent:previous.agent_id})}{' '}
            <button className="btn btn-ghost" onClick={()=>setReader(previous.name)}>{t('View reader history')}</button>
          </div>)}
        </div>
      )}

      {lineRunning && (
        <div className="card" style={{ padding: 14, borderColor: '#f59e0b', background: 'color-mix(in srgb, #f59e0b 12%, var(--panel))' }}>
          <div style={{ display: 'flex', justifyContent: 'space-between', gap: 12, alignItems: 'center', flexWrap: 'wrap' }}>
            <div>
              <div style={{ fontWeight: 700 }}>{t('VoWiFi running on this reader')}</div>
              <div style={{ fontSize: 13, color: 'var(--text-dim)' }}>
                {t('Reading does not stop this line. Conflicting eSIM operations may be rejected while it is active.')}
                {matchedInst ? ` (${t('line')} ${matchedInst.id}${matchedInst.name ? ` · ${matchedInst.name}` : ''})` : ''}
              </div>
            </div>
            <button className="btn btn-primary" onClick={stopLine} disabled={busyOp === 'stop' || !matchedInst}>
              {t(busyOp === 'stop' ? 'Stopping…' : 'Stop line')}
            </button>
          </div>
        </div>
      )}

      {err && (
        <div className="card" style={{ padding: 14, color: '#b91c1c', borderColor: '#fecaca' }}>
          {err}
        </div>
      )}

      {dl && (
        <div className="card" style={{ padding: 16 }}>
          <div style={{ display: 'flex', justifyContent: 'space-between', marginBottom: 12 }}>
            <div style={{ fontWeight: 700 }}>
              {t(!downloadReceipt?.job || downloadReceipt.job.state === 'uncertain' ? 'Download result unknown' : dl.done ? 'Download complete' : dl.error ? 'Download failed' : dl.event === 'cancelling' ? 'Cancelling…' : 'Downloading…')}
            </div>
            <div style={{ display: 'flex', gap: 8 }}>
              {!dl.done && !dl.error && (
                <button className="btn btn-ghost" disabled={!downloadReceipt?.job} onClick={() => api.esimDownloadCancel(downloadReceipt).then(result => applyDownload({...downloadReceipt,job:result.job})).catch((e) => showToast?.(e.message))}>
                  {t('Cancel')}
                </button>
              )}
              {(dl.done || dl.error) && (
                <button className="btn btn-ghost" onClick={dismissDownload}>{t('Dismiss')}</button>
              )}
              {!dl.terminal && !downloadReceipt?.job && <button className="btn btn-ghost" onClick={dismissDownload}>{t('Dismiss')}</button>}
            </div>
          </div>
          <ProgressBar step={dl.step} done={dl.done} error={dl.error} />
          {dl.metadata && (
            <div style={{ marginTop: 12, fontSize: 13, color: 'var(--text-soft)' }}>
              {t('Preview')}: {dl.metadata.profileName || dl.metadata.serviceProviderName || t('profile')}
              {dl.metadata.iccid ? ` · ${dl.metadata.iccid}` : ''}
            </div>
          )}
          {dl.error && <div style={{ marginTop: 10, color: '#ef4444', fontSize: 13 }}>{downloadFailureLabel(dl.error, t)}</div>}
        </div>
      )}

      {downloadHistory}

      <div className="card" style={{ padding: 16 }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8, marginBottom: 10, flexWrap: 'wrap' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <div style={{ fontWeight: 700 }}>{t('Chip')}{ses[0]?.chipLabel ? ` · ${ses[0].chipLabel}` : ''}</div>
            {ses[0]?.presenceState === 'migrated' && ses[0]?.previousAgentId && (
              <span className="u-badge cap-starting">{isZh ? `已迁移自 ${ses[0].previousAgentId}` : `Migrated from ${ses[0].previousAgentId}`}</span>
            )}
          </div>
          {ses[0]?.eid && (
            <button className="btn btn-ghost" style={{ padding: '4px 10px', fontSize: 12 }} disabled={!!busyOp} onClick={async () => {
              const targetEID = ses[0].eid
              const next = await dialogs.prompt(isZh ? '设置该 eUICC 芯片的持久备注名称（跨主机拔插保留）：' : 'Set a durable nickname for this eUICC chip (preserved across hosts):', ses[0].chipLabel || '')
              if (next === null) return
              try {
                await api.mutateResourceLifecycle('euiccs', targetEID, { action: 'set_label', label: next.trim() })
                setSes(prev => prev.map(item => item.eid === targetEID ? { ...item, chipLabel: next.trim() } : item))
                showToast?.(isZh ? '已保存 eUICC 芯片备注' : 'Saved eUICC chip label')
                reloadEuiccInventory()
                await refresh?.()
              } catch (e) { showToast?.(`${t('Error')}: ${e.message}`) }
            }}>
              {isZh ? '备注芯片' : 'Label chip'}
            </button>
          )}
        </div>
        {!hasEuicc ? (
          <div style={{ color: 'var(--text-mute)', fontSize: 13, lineHeight: 1.5 }}>
            {status && !status.available
              ? t('No eUICC inventory available.')
              : loading
                ? t('Reading…')
                : !loaded
                  ? t('Click Load to read chip info from this card (uses lpac / PC/SC).')
                  : emptyReason === 'no-card'
                    ? t('This reader holds no card, so nothing could be read. For a cellular module the card arrives over its SIM bridge — check that the module is still connected.')
                    : t('This card is not an eUICC / eSIM. Ordinary USIM cards cannot be managed here.')}
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 12, fontSize: 13 }}>
            {dual ? (
              <>
                {ses.map((se, i) => (
                  <div key={se.id} style={{ display: 'flex', justifyContent: 'space-between', gap: 12, alignItems: 'flex-start' }}>
                    <div style={{ color: 'var(--text-mute)', fontSize: 11, flexShrink: 0, paddingTop: 2 }}>EID{i + 1}</div>
                    <div style={{ fontFamily: 'ui-monospace, monospace', wordBreak: 'break-all', textAlign: 'right' }}>
                      {se.eid || '—'}
                      {se.eid && (
                        <button className="btn btn-ghost" style={{ marginLeft: 6, padding: '2px 8px', fontSize: 11 }}
                          onClick={() => copyText(se.eid, showToast, t)}>{t('Copy')}</button>
                      )}
                    </div>
                  </div>
                ))}
                <div style={{ display: 'flex', justifyContent: 'space-between', gap: 12, flexWrap: 'wrap' }}>
                  <div style={{ color: 'var(--text-mute)', fontSize: 11 }}>{t('Storage remaining')}</div>
                  <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', fontWeight: 600 }}>
                    {ses.map((se, i) => (
                      <span key={se.id}>SE{i + 1}: {formatBytes(se.freeSpace)}</span>
                    ))}
                  </div>
                </div>
              </>
            ) : (
              <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))', gap: 12 }}>
                <div>
                  <div style={{ color: 'var(--text-mute)', fontSize: 11 }}>EID</div>
                  <div style={{ fontFamily: 'ui-monospace, monospace', wordBreak: 'break-all' }}>
                    {ses[0]?.eid || '—'}
                    {ses[0]?.eid && (
                      <button className="btn btn-ghost" style={{ marginLeft: 6, padding: '2px 8px', fontSize: 11 }}
                        onClick={() => copyText(ses[0].eid, showToast, t)}>{t('Copy')}</button>
                    )}
                  </div>
                </div>
                <div>
                  <div style={{ color: 'var(--text-mute)', fontSize: 11 }}>{t('Default SM-DP+')}</div>
                  <div>{ses[0]?.defaultDpAddress || ses[0]?.chip?.defaultDpAddress || '—'}</div>
                </div>
                <div>
                  <div style={{ color: 'var(--text-mute)', fontSize: 11 }}>{t('Free NVM')}</div>
                  <div>{formatBytes(ses[0]?.freeSpace ?? ses[0]?.chip?.freeNonVolatileMemory)}</div>
                </div>
              </div>
            )}
            <div>
              <div style={{ color: 'var(--text-mute)', fontSize: 11 }}>{t('IMEI for download')}</div>
              <div>{imeiDefault || t('— (lpac default TAC)')}</div>
            </div>
          </div>
        )}
      </div>

      <div className="card" style={{ padding: 16 }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
          <div style={{ fontWeight: 700 }}>{t('Profiles')}</div>
          <div style={{ fontSize: 12, color: 'var(--text-mute)' }}>{profilesAvailable ? t('{count} profile(s)', { count: profiles.length }) : '—'}</div>
        </div>
        {cachedAt > 0 && !loaded && (
          <div style={{ fontSize: 12, color: 'var(--text-mute)', marginBottom: 10 }}>
            {t(readerOnline ? 'Cached view from {time}; actions require current Agent capabilities.' : 'Historical snapshot from {time}; profile states are not live and actions are unavailable.', { time: new Date(cachedAt).toLocaleString() })}
          </div>
        )}
        {!profiles.length ? (
          <div style={{ color: 'var(--text-mute)', fontSize: 13 }}>
            {loading
              ? t('Reading…')
              : profilesAvailable
                ? t('No profiles on this eUICC.')
                : hasEuicc
                  ? t('Profile inventory unavailable.')
                  : !loaded
                    ? t('Click Load to list profiles.')
                    : t('No profiles to show.')}
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
            {(dual ? ses : [{ ...ses[0], profiles }]).map((se) => {
              const seProfiles = se.profiles || []
              if (dual && !seProfiles.length && !se.eid) return null
              return (
                <div key={se.id || 'default'}>
                  {dual && (
                    <div style={{
                      display: 'flex', justifyContent: 'space-between', alignItems: 'baseline',
                      marginBottom: 10, fontSize: 13, fontWeight: 700,
                    }}>
                      <span>{se.label || se.id}: <span style={{ fontFamily: 'ui-monospace, monospace', fontWeight: 500, fontSize: 12 }}>{se.eid || '—'}</span></span>
                      <span style={{ fontSize: 12, color: 'var(--text-mute)', fontWeight: 500 }}>{seProfiles.length}</span>
                    </div>
                  )}
                  {!seProfiles.length ? (
                    <div style={{ color: 'var(--text-mute)', fontSize: 13, marginBottom: dual ? 8 : 0 }}>{t('No profiles on this SE.')}</div>
                  ) : (
                    <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                      {seProfiles.map((p) => {
                        const enabled = String(p.profileState || '').toLowerCase() === 'enabled'
                        const target = seTarget(reader, se, p)
                        const title = profileDisplayName(p, t('Profile'))
                        return (
                          <div key={`${se.id}:${p.iccid}`} style={{
                            border: `1px solid ${enabled ? 'color-mix(in srgb, var(--primary) 35%, var(--border))' : 'var(--border)'}`,
                            borderRadius: 12, padding: '12px 14px',
                            background: enabled ? 'color-mix(in srgb, var(--primary) 6%, var(--panel))' : 'transparent',
                            display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 12,
                          }}>
                            <div style={{ minWidth: 0, flex: 1 }}>
                              <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0 }}>
                                <span style={{
                                  fontWeight: 700, fontSize: 14, overflow: 'hidden',
                                  textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                                }}>
                                  {title}
                                </span>
                                <StatePill state={p.profileState} />
                              </div>
                              <div style={{
                                marginTop: 4, fontSize: 12, color: 'var(--text-mute)',
                                fontFamily: 'ui-monospace, monospace', overflow: 'hidden',
                                textOverflow: 'ellipsis', whiteSpace: 'nowrap',
                              }}>
                                {p.iccid}
                              </div>
                            </div>
                            <div style={{ display: 'flex', gap: 6, flexShrink: 0, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
                              {!enabled && !(p.profileNickname || '').includes('[MDD-DELETED]') && (
                                <button className="btn btn-primary" disabled={!!busyOp || !readerOnline || !se.capabilities?.profile_management}
                                  onClick={() => switchProfile(p, se)}>
                                  {t('Enable')}
                                </button>
                              )}
                              {enabled && (
                                <button className="btn btn-ghost" disabled={!!busyOp || !readerOnline || !se.capabilities?.profile_management}
                                  onClick={() => runProfileOp('Disable', () => api.esimDisable(p.iccid, target))}>
                                  {t('Disable')}
                                </button>
                              )}
                              <button className="btn btn-ghost" disabled={!!busyOp || !readerOnline || !se.capabilities?.profile_management}
                                onClick={() => setRenameTarget({ se, profile: p })}>
                                {t('Rename')}
                              </button>
                              {(p.profileNickname || '').includes('[MDD-DELETED]') && <span role="status">历史软删除标识：启用前请手动去标识</span>}
                              <button className="btn btn-danger-outline" disabled={!!busyOp || !readerOnline || enabled || !se.capabilities?.profile_deletion} title={enabled?'请先禁用此 profile':!se.capabilities?.profile_deletion?'需要支持标准删除的新 Agent':'永久删除卡内 profile，通知可能暂未送达'}
                                  onClick={async () => {
                                    if (operationBusy.current) return
                                    if (!(await dialogs.confirm(`永久删除 ${profileDisplayName(p)}？卡内 profile 将被实际删除，无法在本机撤销。`))) return
                                    if (!(await dialogs.confirm('删除后网络可能中断，通知可能待送达或结果未知。通知会保留，不能保证服务商已开放重新下载。确认继续？'))) return
                                    if ((await dialogs.prompt('请输入此测试/目标 profile 的完整 ICCID 确认：')) !== p.iccid) return
                                    await runProfileOp('Delete', async () => {
                                      let result
                                      try{result=await api.deleteEuiccProfile(se.eid,p.iccid,{operation_id:`delete-${crypto.randomUUID()}`,confirm_iccid:p.iccid,confirm_permanent_delete:true,confirm_delivery_may_be_pending:true})}finally{setDeletionRefresh(value=>value+1)}
                                      if(!['deleted','deleted_observed'].includes(result.operation?.state))throw new Error('删除结果未确认；请从删除记录恢复状态，不要重复删除。')
                                      return result
                                    })
                                  }}>永久删除</button>
                              <button className="btn btn-ghost" disabled={!!busyOp} onClick={async()=>{
                                try{const result=await api.euiccSoftDeleteRecord(se.eid,p.iccid);(await dialogs.alert(result.found?(result.history||[result.event]).map(event=>`时间：${event.created_at}\n软删除状态：${event.state}\n通知状态：${event.notification_state}\n原昵称：${event.original_nickname}\n操作：${event.operation_id}`).join('\n\n'):'没有本地软删除记录。'))}catch(error){showToast?.(error.message)}
                              }}>删除记录</button>
                            </div>
                          </div>
                        )
                      })}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        )}
      </div>

      <div className="card" style={{ padding: 16 }}>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 10 }}>
          <div style={{ fontWeight: 700 }}>{t('Notifications')}</div>
          <button className="btn btn-ghost" disabled={!!busyOp || !readerOnline || !notifications.length || notifications.some(item => item.event === 'delete')}
            onClick={async () => {
              if (!(await dialogs.confirm(t('Send the displayed stored notifications once?')))) return
              return runProfileOp('Process notifications', async () => {
              for (const se of ses) {
                const ordinary=(se.notifications||[]).filter(note=>note.event!=='delete')
                if (!ordinary.length) continue
                await api.esimNotificationsProcess({...seTarget(reader, se),notifications:ordinary,confirmed:true})
              }
            }) }}>
            {t('Process all')}
          </button>
        </div>
        {ses.map(se=><DeletionNotifications key={se.eid} eid={se.eid} refreshKey={deletionRefresh}/>)}
        {ses.some(se=>se.notification_error) && <p role="alert" className="u-error">{ses.map(se=>se.notification_error?t(se.notification_error):'').filter(Boolean).join(' · ')}</p>}
        {!notifications.length ? (!ses.some(se=>se.notification_error) &&
          <div style={{ color: 'var(--text-mute)', fontSize: 13 }}>
            {loading
              ? t('Reading…')
              : !ses.length || ses.some(se => se.notifications_read !== true)
                ? t('Click Load to list notifications.')
                : hasEuicc
                  ? t('No pending notifications.')
                  : t('No notifications to show.')}
          </div>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            {(dual ? ses : [{ ...ses[0], notifications }]).map((se) => {
              const notes = (se.notifications || []).filter(note=>note.event!=='delete')
              if (dual && !notes.length) return null
              return (
                <div key={`n-${se.id || 'default'}`}>
                  {dual && (
                    <div style={{ marginBottom: 8, fontSize: 13, fontWeight: 700 }}>
                      {se.label || se.id}: <span style={{ fontFamily: 'ui-monospace, monospace', fontWeight: 500, fontSize: 12 }}>{se.eid || '—'}</span>
                    </div>
                  )}
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                    {notes.map((n) => {
                      const target = { ...seTarget(reader, se), seq: n.seqNumber ?? n.seq }
                      return (
                        <div key={`${se.id}:${n.seqNumber ?? n.seq}`} style={{
                          display: 'flex', justifyContent: 'space-between', gap: 8, alignItems: 'center',
                          border: '1px solid var(--border)', borderRadius: 10, padding: '8px 10px', fontSize: 13,
                        }}>
                          <div>
                            <div style={{ fontWeight: 600 }}>#{n.seqNumber ?? n.seq} · {n.profileManagementOperation || n.operation || 'notify'}</div>
                            <div style={{ color: 'var(--text-dim)', fontSize: 12 }}>
                              {n.iccid || '—'} · {n.notificationAddress || n.address || ''}
                            </div>
                          </div>
                          <div style={{ display: 'flex', gap: 6 }}>
                            <button className="btn btn-ghost" style={{ color: '#e11d48', borderColor: '#fca5a5' }}
                              disabled={true}
                              title={t('Replay deletion/management notification to SM-DP+/SM-DS')}
                              onClick={() => setReplayTarget({ se, notification: n })}>
                              {t('Replay')}
                            </button>
                            <button className="btn btn-ghost" disabled={!!busyOp || !readerOnline || n.event === 'delete'}
                              onClick={async () => { if ((await dialogs.confirm(t('Send this exact stored notification once?')))) runProfileOp('Process', () => api.esimNotificationsProcess({...target,confirmed:true})) }}>
                              {t('Send')}
                            </button>
                            <button className="btn btn-ghost" disabled={!!busyOp || !readerOnline || n.event === 'delete'}
                              onClick={async () => { if ((await dialogs.confirm(t('Confirm the receiver acknowledged this notification and remove it from the card?')))) runProfileOp('Remove', () => api.esimNotificationRemove(n.seqNumber ?? n.seq, {...target,confirmed:true,receiver_acknowledged:true})) }}>
                              {t('Remove')}
                            </button>
                          </div>
                        </div>
                      )
                    })}
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </div>

      {showDl && (
        <DownloadModal
          reader={reader}
          ses={ses}
          imeiDefault={imeiDefault}
          showToast={showToast}
          onClose={() => setShowDl(false)}
          onStarted={applyDownload}
        />
      )}

      {renameTarget && (
        <RenameModal
          profile={renameTarget.profile}
          busy={busyOp === 'Nickname'}
          onClose={() => setRenameTarget(null)}
          onSave={(nick) => {
            const { se, profile } = renameTarget
            const target = seTarget(reader, se, profile)
            runProfileOp('Nickname', () => api.esimNickname(profile.iccid, nick, target)
              .then(result => { setRenameTarget(null); return result }))
          }}
        />
      )}

      {replayTarget && (
        <ReplayNotificationModal
          target={seTarget(reader, replayTarget.se)}
          notification={replayTarget.notification}
          busy={busyOp === 'Replay'}
          onClose={() => setReplayTarget(null)}
          onConfirm={() => {
            const { se, notification } = replayTarget
            const target = {
              ...seTarget(reader, se),
              seq: notification.seqNumber ?? notification.seq,
              iccid: notification.iccid,
              confirmed: true,
            }
            runProfileOp('Replay', async () => {
              await api.esimReplayNotification(target)
              setReplayTarget(null)
              showToast?.(t('Notification replayed successfully'))
            })
          }}
        />
      )}
    </div>
  )
}
