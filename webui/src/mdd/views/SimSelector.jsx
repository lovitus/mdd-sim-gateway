import React, { useEffect } from 'react'
import { useI18n } from '../i18n.jsx'
import { buildRichLineOption, euiccActiveProfileMeta, formatMiddleEllipsis, lineEndpointLabel } from '../linePresentation.js'
import RichSelect from './RichSelect.jsx'

// Per-page 2-line rich SIM/line picker for multi-SIM setups.
// Line 1: Nickname / Line Name + Phone Number (MSISDN) + Status Badge/Dot
// Line 2: Middle-truncated ICCID (894411…2420) + Carrier/Country pill + Route / Agent host tag
export default function SimSelector({
  instances = [],
  cards = [],
  devices = [],
  agents = [],
  selected,
  setSelected,
  label = 'Active SIM / line',
  callCoordinator,
  showVoiceReadiness = false,
  service,
}) {
  const { t } = useI18n()

  const options = []
  const seenIds = new Set()

  // A PC/SC index is only a current transport slot. Match a line by its persisted id/ICCID;
  // reconnecting another card into a reused slot must never borrow this line's label.
  for (const inst of instances) {
    if (inst?.confirmed_removed) continue
    seenIds.add(String(inst.id))
    options.push(buildRichLineOption(inst, {
      cards,
      devices,
      agents,
      service,
      showVoiceReadiness,
      callCoordinator,
      translate: t,
    }))
  }

  // Physical cards detected in readers that do not yet have explicit line configs
  for (const card of cards) {
    if (!card.present) continue
    const matchedId = card.matched ? String(card.matched) : null
    if (matchedId && seenIds.has(matchedId)) continue
    if (card.iccid && instances.some(inst => String(inst.iccid) === String(card.iccid))) continue
    const cardId = `unconfigured:${JSON.stringify([card.agent_id || '', card.name || '', card.iccid || '', card.index ?? null])}`
    if (seenIds.has(cardId)) continue
    seenIds.add(cardId)

    const endpoint = lineEndpointLabel(card, null, null, t)
    const euiccMeta = euiccActiveProfileMeta(card, card.iccid)
    const profileName = euiccMeta.nickname || card.spn || card.profile_name || euiccMeta.providerName ||
      card.carrier || (card.mcc && card.mnc ? `${card.mcc}-${card.mnc}` : '') || t('SIM')
    const phone = Array.isArray(card.sim?.msisdns) ? (card.sim.msisdns.find(Boolean) || '') : ''
    const agent = agents.find(a => String(a?.agent_id || a?.id || '') === String(card.agent_id || ''))
    const hostLabel = agent?.label || agent?.meta?.hostname || card.agent_id || ''
    const badges = [
      endpoint !== t('Device not reported') ? endpoint : '',
      hostLabel,
      !card.iccid && card.imsi ? `IMSI ${formatMiddleEllipsis(card.imsi)}` : '',
    ].filter(Boolean)

    options.push({
      id: cardId,
      value: cardId,
      title: profileName,
      phone,
      iccid: card.iccid || '',
      status: t('Configure this SIM first'),
      statusTone: 'warning',
      badges,
      raw: card,
      isOnline: true,
      disabled: true,
      keywords: [profileName, phone, card.iccid, endpoint, hostLabel, card.agent_id].filter(Boolean),
    })
  }

  const selectedId = selected?.id ? String(selected.id) : (typeof selected === 'string' ? selected : '')
  const selectable = options.filter(option=>!option.disabled)

  useEffect(() => {
    if (selectable.length > 0 && (!selectedId || !selectable.some(o => o.id === selectedId))) {
      setSelected((selectable.find(option => option.isOnline) || selectable[0]).id)
    }
  }, [selectedId, options.map(o => o.id).join(',')]) // eslint-disable-line react-hooks/exhaustive-deps

  if (!options.length) return null

  return (
    <div className="card u-sim-selector-bar">
      <span className="u-sim-selector-label">{t(label)}</span>
      <RichSelect
        ariaLabel={t(label)}
        options={options}
        value={selectedId || selectable[0]?.id || ''}
        disabled={!selectable.length}
        placeholder={t('Configure this SIM first')}
        onChange={val => setSelected(val)}
        style={{ flex: 1, maxWidth: 640, minWidth: 0 }}
      />
      {selectable.length === 1 && <span className="u-sim-selector-only">{t('only line')}</span>}
      {false && options.map(opt => <option key={opt.id} value={opt.id} disabled={opt.disabled}>{opt.label}</option>)}
    </div>
  )
}
