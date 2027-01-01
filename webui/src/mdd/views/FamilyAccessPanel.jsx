import React, { useCallback, useEffect, useState } from 'react'
import { dialogs } from '../../dialogs.js'
import { api } from '../api.js'
import { useI18n } from '../i18n.jsx'

const DEFAULT_GRANT = {
  capabilities: {
    view_availability: true,
    dial_outbound: false,
    receive_incoming_ring: false,
    answer_incoming: false,
    send_sms: false,
    read_received_sms: false,
    view_history: 'own_only',
    media_privacy_policy: 'relay_only',
  },
  destination_policy: {
    allowed_countries: [],
    denied_countries: [],
    allow_premium_rate: false,
    allow_satellite: false,
    allow_short_codes: false,
    allow_mmi: false,
    allow_emergency: false,
  },
  usage_quota: {
    window: 'monthly',
    max_call_minutes: 0,
    max_sms_parts: 0,
  },
}

const parseCountryList = value => String(value || '')
  .split(/[\s,;]+/)
  .map(item => item.trim().toUpperCase())
  .filter(item => /^[A-Z]{2}$/.test(item))

export default function FamilyAccessPanel({ instances = [], showToast }) {
  const { t, language } = useI18n()
  const isZh = language === 'zh'
  const [principals, setPrincipals] = useState([])
  const [grants, setGrants] = useState([])
  const [loading, setLoading] = useState(true)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const [newUser, setNewUser] = useState({ username: '', display_name: '', password: '' })
  const [selectedPrincipalID, setSelectedPrincipalID] = useState('')
  const [selectedLineID, setSelectedLineID] = useState('')
  const [draft, setDraft] = useState(DEFAULT_GRANT)
  const [allowedCountriesText, setAllowedCountriesText] = useState('')
  const [deniedCountriesText, setDeniedCountriesText] = useState('')

  const load = useCallback(async () => {
    setLoading(true)
    setError('')
    try {
      const [pRes, gRes] = await Promise.all([api.accessPrincipals(), api.accessGrants()])
      const pList = Array.isArray(pRes?.principals) ? pRes.principals : []
      const gList = Array.isArray(gRes?.grants) ? gRes.grants : []
      setPrincipals(pList)
      setGrants(gList)
      setSelectedPrincipalID(prev => {
        if (prev && pList.some(p => p.id === prev && p.role === 'member')) return prev
        return pList.find(p => p.role === 'member')?.id || ''
      })
      setSelectedLineID(prev => {
        if (prev && instances.some(l => String(l.id) === String(prev))) return prev
        return instances[0]?.id ? String(instances[0].id) : ''
      })
    } catch (err) {
      setError(err.message || 'access_control_unavailable')
    } finally {
      setLoading(false)
    }
  }, [instances])

  useEffect(() => {
    void load()
  }, [load])

  useEffect(() => {
    const existing = grants.find(
      g => g.principal_id === selectedPrincipalID && String(g.line_id) === String(selectedLineID),
    )
    if (existing) {
      setDraft({
        capabilities: { ...DEFAULT_GRANT.capabilities, ...(existing.capabilities || {}) },
        destination_policy: { ...DEFAULT_GRANT.destination_policy, ...(existing.destination_policy || {}) },
        usage_quota: { ...DEFAULT_GRANT.usage_quota, ...(existing.usage_quota || {}) },
      })
      setAllowedCountriesText((existing.destination_policy?.allowed_countries || []).join(', '))
      setDeniedCountriesText((existing.destination_policy?.denied_countries || []).join(', '))
    } else {
      setDraft(DEFAULT_GRANT)
      setAllowedCountriesText('')
      setDeniedCountriesText('')
    }
  }, [grants, selectedPrincipalID, selectedLineID])

  const createMember = async event => {
    event.preventDefault()
    if (busy || !newUser.username.trim() || newUser.password.length < 10) return
    setBusy(true)
    try {
      await api.createPrincipal({
        username: newUser.username.trim(),
        display_name: newUser.display_name.trim() || newUser.username.trim(),
        role: 'member',
        password: newUser.password,
      })
      setNewUser({ username: '', display_name: '', password: '' })
      showToast?.(t('Family member account created'))
      await load()
    } catch (err) {
      showToast?.(err.message)
    } finally {
      setBusy(false)
    }
  }

  const toggleDisabled = async principal => {
    if (busy || principal.role === 'owner') return
    setBusy(true)
    try {
      await api.updatePrincipal(principal.id, { disabled: !principal.disabled })
      showToast?.(principal.disabled ? t('Member re-enabled') : t('Member disabled and active sessions revoked'))
      await load()
    } catch (err) {
      showToast?.(err.message)
    } finally {
      setBusy(false)
    }
  }

  const removePrincipal = async principal => {
    if (busy || principal.role === 'owner') return
    if (!(await dialogs.confirm(t('Delete member "{username}" and revoke all grants?', { username: principal.username })))) return
    setBusy(true)
    try {
      await api.deletePrincipal(principal.id)
      showToast?.(t('Member removed'))
      await load()
    } catch (err) {
      showToast?.(err.message)
    } finally {
      setBusy(false)
    }
  }

  const toggleReadReceivedSMS = async checked => {
    if (checked && !draft.capabilities.read_received_sms) {
      const msg = isZh
        ? '安全提示：授予“读取接收短信”权限后，该成员将能够读取此号码收到的银行、账户登录及其他一次性验证码 (OTP)。确认授予吗？'
        : 'Security warning: granting "Read received SMS" exposes inbound OTP / 2FA verification codes on this line to this member. Continue?'
      if (!(await dialogs.confirm(msg))) return
    }
    setDraft(prev => ({
      ...prev,
      capabilities: { ...prev.capabilities, read_received_sms: checked },
    }))
  }

  const saveGrant = async () => {
    if (busy || !selectedPrincipalID || !selectedLineID) return
    setBusy(true)
    try {
      const payload = {
        capabilities: { ...draft.capabilities },
        destination_policy: {
          ...draft.destination_policy,
          allowed_countries: parseCountryList(allowedCountriesText),
          denied_countries: parseCountryList(deniedCountriesText),
        },
        usage_quota: {
          window: draft.usage_quota.window === 'daily' ? 'daily' : 'monthly',
          max_call_minutes: Math.max(0, Number(draft.usage_quota.max_call_minutes || 0)),
          max_sms_parts: Math.max(0, Number(draft.usage_quota.max_sms_parts || 0)),
        },
      }
      await api.saveAccessGrant(selectedPrincipalID, selectedLineID, payload)
      showToast?.(t('Line access grant saved'))
      await load()
    } catch (err) {
      showToast?.(err.message)
    } finally {
      setBusy(false)
    }
  }

  const revokeGrant = async (principalID, lineID) => {
    if (busy) return
    if (!(await dialogs.confirm(t('Revoke this member’s access to this line immediately?')))) return
    setBusy(true)
    try {
      await api.deleteAccessGrant(principalID, lineID)
      showToast?.(t('Line access grant revoked immediately'))
      await load()
    } catch (err) {
      showToast?.(err.message)
    } finally {
      setBusy(false)
    }
  }

  const members = principals.filter(p => p.role === 'member')

  return (
    <div data-section="family-access">
      <h2>{t('Family & Access')}</h2>
      <p className="u-hint">
        {isZh
          ? '为家庭成员分配按线路最小权限（默认中继隐私保护，默认不授予读取接收短信以保护 OTP 验证码）。目标号码国家限制与 VoWiFi 出口国家相互独立。'
          : 'Assign least-privilege per-line grants to family members (default relay-only privacy and read_received_sms disabled to protect OTP codes). Destination country policy is independent of VoWiFi egress country.'}
      </p>
      {error && <p role="alert" className="u-error">{error}</p>}
      {loading && <p>{t('Loading…')}</p>}

      <h3>{t('Accounts & principals')}</h3>
      <div style={{ marginBottom: 12 }}>
        {principals.map(p => (
          <div className="u-detail" key={p.id} style={{ flexWrap: 'wrap', gap: 8 }}>
            <span>
              <b>{p.display_name || p.username}</b> ({p.username}) · {p.role}
              {p.disabled ? ` · ${t('Disabled')}` : ''} · rev {p.grant_revision || 0}
            </span>
            {p.role === 'member' && (
              <div className="u-inline">
                <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => toggleDisabled(p)}>
                  {p.disabled ? t('Enable') : t('Disable')}
                </button>
                <button type="button" className="btn btn-ghost" disabled={busy} style={{ color: '#ef4444' }} onClick={() => removePrincipal(p)}>
                  {t('Delete')}
                </button>
              </div>
            )}
          </div>
        ))}
      </div>

      <form onSubmit={createMember} style={{ marginBottom: 18 }}>
        <h4>{t('Add family member')}</h4>
        <div className="u-form-grid">
          <div>
            <label>{t('Username')}</label>
            <input value={newUser.username} onChange={e => setNewUser(prev => ({ ...prev, username: e.target.value }))} placeholder="alice" required />
          </div>
          <div>
            <label>{t('Display name')}</label>
            <input value={newUser.display_name} onChange={e => setNewUser(prev => ({ ...prev, display_name: e.target.value }))} placeholder="Alice" />
          </div>
          <div>
            <label>{t('Password (write-only, min 10 chars)')}</label>
            <input type="password" minLength={10} value={newUser.password} onChange={e => setNewUser(prev => ({ ...prev, password: e.target.value }))} required />
          </div>
        </div>
        <button type="submit" className="btn btn-primary" disabled={busy || !newUser.username.trim() || newUser.password.length < 10}>
          {t('Create member')}
        </button>
      </form>

      <h3>{t('Per-line grant editor')}</h3>
      {members.length === 0 ? (
        <p className="u-note">{t('Create a member account above to configure line grants.')}</p>
      ) : (
        <div>
          <div className="u-form-grid">
            <div>
              <label>{t('Member')}</label>
              <select value={selectedPrincipalID} onChange={e => setSelectedPrincipalID(e.target.value)}>
                {members.map(m => (
                  <option key={m.id} value={m.id}>{m.display_name || m.username} ({m.username})</option>
                ))}
              </select>
            </div>
            <div>
              <label>{t('Line')}</label>
              <select value={selectedLineID} onChange={e => setSelectedLineID(e.target.value)}>
                {instances.map(l => (
                  <option key={l.id} value={String(l.id)}>{l.name || l.id}</option>
                ))}
              </select>
            </div>
          </div>

          <div className="u-form-grid" style={{ marginTop: 10 }}>
            <label><input type="checkbox" className="u-toggle" checked={draft.capabilities.view_availability} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, view_availability: e.target.checked } }))} />{t('View line availability')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.capabilities.dial_outbound} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, dial_outbound: e.target.checked } }))} />{t('Dial outbound calls')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.capabilities.receive_incoming_ring} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, receive_incoming_ring: e.target.checked } }))} />{t('Receive incoming ring')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.capabilities.answer_incoming} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, answer_incoming: e.target.checked } }))} />{t('Answer incoming calls')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.capabilities.send_sms} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, send_sms: e.target.checked } }))} />{t('Send SMS')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.capabilities.read_received_sms} onChange={e => void toggleReadReceivedSMS(e.target.checked)} />{t('Read received SMS (exposes OTP codes)')}</label>
            <div>
              <label>{t('History scope')}</label>
              <select value={draft.capabilities.view_history} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, view_history: e.target.value } }))}>
                <option value="own_only">{t('Own activity only')}</option>
                <option value="line_all">{t('All activity on line')}</option>
              </select>
            </div>
            <div>
              <label>{t('Media privacy policy')}</label>
              <select value={draft.capabilities.media_privacy_policy} onChange={e => setDraft(p => ({ ...p, capabilities: { ...p.capabilities, media_privacy_policy: e.target.value } }))}>
                <option value="relay_only">{t('TURN relay only (hide peer IP)')}</option>
                <option value="direct_allowed">{t('Allow direct peer WebRTC')}</option>
              </select>
            </div>
          </div>

          <h4 style={{ marginTop: 12 }}>{t('Destination country & class policy')}</h4>
          <div className="u-form-grid">
            <div>
              <label>{t('Allowed ISO-2 countries (comma-separated, e.g. US, GB)')}</label>
              <input value={allowedCountriesText} onChange={e => setAllowedCountriesText(e.target.value)} placeholder="US, CA, GB" />
            </div>
            <div>
              <label>{t('Denied ISO-2 countries (overrides allowlist)')}</label>
              <input value={deniedCountriesText} onChange={e => setDeniedCountriesText(e.target.value)} placeholder="JM, BS" />
            </div>
            <label><input type="checkbox" className="u-toggle" checked={draft.destination_policy.allow_short_codes} onChange={e => setDraft(p => ({ ...p, destination_policy: { ...p.destination_policy, allow_short_codes: e.target.checked } }))} />{t('Allow short codes')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.destination_policy.allow_premium_rate} onChange={e => setDraft(p => ({ ...p, destination_policy: { ...p.destination_policy, allow_premium_rate: e.target.checked } }))} />{t('Allow premium-rate numbers')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.destination_policy.allow_satellite} onChange={e => setDraft(p => ({ ...p, destination_policy: { ...p.destination_policy, allow_satellite: e.target.checked } }))} />{t('Allow satellite numbers')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.destination_policy.allow_mmi} onChange={e => setDraft(p => ({ ...p, destination_policy: { ...p.destination_policy, allow_mmi: e.target.checked } }))} />{t('Allow MMI/USSD codes')}</label>
            <label><input type="checkbox" className="u-toggle" checked={draft.destination_policy.allow_emergency} onChange={e => setDraft(p => ({ ...p, destination_policy: { ...p.destination_policy, allow_emergency: e.target.checked } }))} />{t('Allow emergency numbers')}</label>
          </div>

          <h4 style={{ marginTop: 12 }}>{t('Usage quota')}</h4>
          <div className="u-form-grid">
            <div>
              <label>{t('Quota window')}</label>
              <select value={draft.usage_quota.window} onChange={e => setDraft(p => ({ ...p, usage_quota: { ...p.usage_quota, window: e.target.value } }))}>
                <option value="monthly">{t('Monthly')}</option>
                <option value="daily">{t('Daily')}</option>
              </select>
            </div>
            <div>
              <label>{t('Max call minutes (0 = unlimited)')}</label>
              <input type="number" min={0} value={draft.usage_quota.max_call_minutes} onChange={e => setDraft(p => ({ ...p, usage_quota: { ...p.usage_quota, max_call_minutes: Number(e.target.value) } }))} />
            </div>
            <div>
              <label>{t('Max SMS parts (0 = unlimited)')}</label>
              <input type="number" min={0} value={draft.usage_quota.max_sms_parts} onChange={e => setDraft(p => ({ ...p, usage_quota: { ...p.usage_quota, max_sms_parts: Number(e.target.value) } }))} />
            </div>
          </div>

          <div className="u-inline" style={{ marginTop: 12 }}>
            <button type="button" className="btn btn-primary" disabled={busy || !selectedPrincipalID || !selectedLineID} onClick={saveGrant}>
              {t('Save grant')}
            </button>
            {grants.some(g => g.principal_id === selectedPrincipalID && String(g.line_id) === String(selectedLineID)) && (
              <button type="button" className="btn btn-ghost" style={{ color: '#ef4444' }} disabled={busy} onClick={() => revokeGrant(selectedPrincipalID, selectedLineID)}>
                {t('Revoke grant')}
              </button>
            )}
          </div>
        </div>
      )}
    </div>
  )
}
