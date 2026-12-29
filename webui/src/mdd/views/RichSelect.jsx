import React, { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { useI18n } from '../i18n.jsx'
import { formatMiddleEllipsis } from '../linePresentation.js'

const useIsomorphicLayoutEffect = typeof window !== 'undefined' ? useLayoutEffect : useEffect

function normalizeQuery(text) {
  return String(text || '').trim().toLowerCase()
}

function compactDigits(text) {
  return String(text || '').replace(/[\s()-]/g, '').toLowerCase()
}

function matchesOption(option, rawQuery) {
  const q = normalizeQuery(rawQuery)
  if (!q) return true
  const qCompact = compactDigits(q)
  const fields = [
    option.title,
    option.phone,
    option.iccid,
    option.iccid ? String(option.iccid).slice(-4) : '',
    option.secondary,
    option.status,
    option.group,
    ...(option.badges || []),
    ...(option.keywords || []),
  ].filter(Boolean)
  return fields.some(field => {
    const text = String(field).toLowerCase()
    if (text.includes(q)) return true
    if (qCompact.length >= 2 && compactDigits(text).includes(qCompact)) return true
    return false
  })
}

export default function RichSelect({
  options = [],
  value = '',
  onChange,
  placeholder = '',
  disabled = false,
  id,
  ariaLabel,
  labelId,
  searchPlaceholder,
  searchThreshold = 4,
  searchable,
  className = '',
  style,
  compact = false,
  portal = false,
}) {
  const { t } = useI18n()
  const baseId = useId()
  const listboxId = `${baseId}-listbox`
  const rootRef = useRef(null)
  const triggerRef = useRef(null)
  const popoverRef = useRef(null)
  const searchRef = useRef(null)
  const listRef = useRef(null)

  const [open, setOpen] = useState(false)
  const [query, setQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(-1)
  const [portalStyle, setPortalStyle] = useState(null)

  const selectedOption = useMemo(
    () => options.find(opt => String(opt.value) === String(value)) || null,
    [options, value],
  )

  const showSearch = searchable ?? options.length > searchThreshold

  const filtered = useMemo(
    () => (query ? options.filter(opt => matchesOption(opt, query)) : options),
    [options, query],
  )

  const firstEnabledIndex = list => list.findIndex(opt => !opt.disabled)
  const lastEnabledIndex = list => {
    for (let i = list.length - 1; i >= 0; i -= 1) {
      if (!list[i].disabled) return i
    }
    return -1
  }

  const openMenu = (initialPosition = 'selected') => {
    if (disabled) return
    setQuery('')
    setOpen(true)
    const selectedIdx = options.findIndex(opt => !opt.disabled && String(opt.value) === String(value))
    if (initialPosition === 'last') {
      setActiveIndex(lastEnabledIndex(options))
    } else if (selectedIdx >= 0) {
      setActiveIndex(selectedIdx)
    } else {
      setActiveIndex(firstEnabledIndex(options))
    }
  }

  const closeMenu = (restoreFocus = false) => {
    setOpen(false)
    setQuery('')
    if (restoreFocus) {
      requestAnimationFrame(() => triggerRef.current?.focus())
    }
  }

  const updatePortalPosition = useCallback(() => {
    if (!portal || !triggerRef.current) return
    const rect = triggerRef.current.getBoundingClientRect()
    const vw = window.innerWidth || 1280
    const vh = window.innerHeight || 800
    const margin = 8
    const gap = 5
    const desiredWidth = Math.max(rect.width, Math.min(340, vw - margin * 2))
    const width = Math.min(desiredWidth, vw - margin * 2)
    let left = rect.left
    if (left + width > vw - margin) {
      left = Math.max(margin, vw - width - margin)
    }
    left = Math.max(margin, left)
    const spaceBelow = vh - rect.bottom - margin - gap
    const spaceAbove = rect.top - margin - gap
    const openAbove = spaceBelow < 200 && spaceAbove > spaceBelow
    const maxHeight = Math.max(140, Math.min(380, openAbove ? spaceAbove : spaceBelow))
    if (openAbove) {
      setPortalStyle({
        position: 'fixed',
        left: Math.round(left),
        bottom: Math.round(vh - rect.top + gap),
        top: 'auto',
        width: Math.round(width),
        maxHeight: Math.round(maxHeight),
      })
    } else {
      setPortalStyle({
        position: 'fixed',
        left: Math.round(left),
        top: Math.round(rect.bottom + gap),
        bottom: 'auto',
        width: Math.round(width),
        maxHeight: Math.round(maxHeight),
      })
    }
  }, [portal])

  useIsomorphicLayoutEffect(() => {
    if (!open || !portal) {
      setPortalStyle(null)
      return undefined
    }
    updatePortalPosition()
    return undefined
  }, [open, portal, updatePortalPosition, options.length])

  useEffect(() => {
    if (!open) return undefined
    const onPointerDown = event => {
      if (rootRef.current?.contains(event.target) || popoverRef.current?.contains(event.target)) {
        return
      }
      setOpen(false)
      setQuery('')
    }
    const onScrollOrResize = event => {
      if (!portal) return
      if (event.type === 'scroll' && popoverRef.current?.contains(event.target)) return
      updatePortalPosition()
    }
    document.addEventListener('mousedown', onPointerDown)
    document.addEventListener('touchstart', onPointerDown, { passive: true })
    if (portal) {
      window.addEventListener('scroll', onScrollOrResize, true)
      window.addEventListener('resize', onScrollOrResize)
    }
    return () => {
      document.removeEventListener('mousedown', onPointerDown)
      document.removeEventListener('touchstart', onPointerDown)
      if (portal) {
        window.removeEventListener('scroll', onScrollOrResize, true)
        window.removeEventListener('resize', onScrollOrResize)
      }
    }
  }, [open, portal, updatePortalPosition])

  useEffect(() => {
    if (!open) return
    if (showSearch) {
      requestAnimationFrame(() => searchRef.current?.focus())
    }
  }, [open, showSearch])

  useEffect(() => {
    if (!open || activeIndex < 0) return
    const el = document.getElementById(`${baseId}-opt-${activeIndex}`)
    el?.scrollIntoView?.({ block: 'nearest' })
  }, [open, activeIndex, baseId])

  const stepActive = delta => {
    if (!filtered.length) return
    let idx = activeIndex
    for (let count = 0; count < filtered.length; count += 1) {
      idx = (idx + delta + filtered.length) % filtered.length
      if (!filtered[idx]?.disabled) {
        setActiveIndex(idx)
        return
      }
    }
  }

  const commitOption = opt => {
    if (!opt || opt.disabled || disabled) return
    onChange?.(opt.value)
    closeMenu(true)
  }

  const handleTriggerKeyDown = event => {
    if (disabled) return
    if (!open) {
      if (event.key === 'ArrowDown' || event.key === 'Enter' || event.key === ' ') {
        event.preventDefault()
        openMenu('selected')
      } else if (event.key === 'ArrowUp') {
        event.preventDefault()
        openMenu('last')
      }
      return
    }
    handleOpenKeyDown(event)
  }

  const handleOpenKeyDown = event => {
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      stepActive(1)
    } else if (event.key === 'ArrowUp') {
      event.preventDefault()
      stepActive(-1)
    } else if (event.key === 'Home') {
      event.preventDefault()
      setActiveIndex(firstEnabledIndex(filtered))
    } else if (event.key === 'End') {
      event.preventDefault()
      setActiveIndex(lastEnabledIndex(filtered))
    } else if (event.key === 'Enter') {
      event.preventDefault()
      const candidate = filtered[activeIndex] || filtered.find(opt => !opt.disabled)
      if (candidate) commitOption(candidate)
    } else if (event.key === 'Escape') {
      event.preventDefault()
      event.stopPropagation()
      closeMenu(true)
    } else if (event.key === 'Tab') {
      setOpen(false)
      setQuery('')
    }
  }

  const activeOption = open && activeIndex >= 0 && activeIndex < filtered.length ? filtered[activeIndex] : null
  const activeDescendant = activeOption ? `${baseId}-opt-${activeIndex}` : undefined
  const triggerLine2 = selectedOption && !compact && (
    selectedOption.iccid ||
    (selectedOption.badges && selectedOption.badges.length > 0) ||
    selectedOption.secondary
  )

  return (
    <div ref={rootRef} className={`u-rich-select ${open ? 'is-open' : ''} ${disabled ? 'is-disabled' : ''} ${className}`.trim()} style={style}>
      <select
        className="u-rs-native-mirror"
        aria-hidden="true"
        tabIndex={-1}
        disabled={disabled}
        value={selectedOption ? String(selectedOption.value) : ''}
        onChange={event => {
          if (!disabled) onChange?.(event.target.value)
        }}
      >
        {!selectedOption && <option value="">{placeholder || '—'}</option>}
        {(() => {
          const elements = []
          let currentGroup = null
          let bucket = []
          const flush = () => {
            if (!bucket.length) return
            if (currentGroup) {
              elements.push(<optgroup key={`grp:${currentGroup}`} label={currentGroup}>{bucket}</optgroup>)
            } else {
              elements.push(...bucket)
            }
            bucket = []
          }
          for (const opt of options) {
            const g = opt.group || null
            if (g !== currentGroup) {
              flush()
              currentGroup = g
            }
            bucket.push(
              <option key={String(opt.value)} value={String(opt.value)} disabled={opt.disabled}>
                {[opt.title, opt.phone, opt.iccid ? formatMiddleEllipsis(opt.iccid) : '', ...(opt.badges || []), opt.secondary, opt.status].filter(Boolean).join(' · ')}
              </option>,
            )
          }
          flush()
          return elements
        })()}
      </select>

      <button
        ref={triggerRef}
        type="button"
        id={id}
        role="combobox"
        aria-label={ariaLabel}
        aria-labelledby={labelId}
        aria-expanded={open}
        aria-haspopup="listbox"
        aria-controls={listboxId}
        aria-activedescendant={!showSearch ? activeDescendant : undefined}
        disabled={disabled}
        className={`u-rs-trigger ${triggerLine2 ? 'is-two-line' : 'is-single-line'}`}
        onClick={() => (open ? closeMenu(false) : openMenu('selected'))}
        onKeyDown={handleTriggerKeyDown}
      >
        {selectedOption ? (
          <>
            {selectedOption.statusTone && <span className={`u-rs-dot tone-${selectedOption.statusTone}`} aria-hidden="true" />}
            <span className="u-rs-trigger-body">
              <span className="u-rs-row1">
                <span className="u-rs-title">{selectedOption.renderTitle || selectedOption.title}</span>
                {selectedOption.phone && <span className="mono u-rs-phone">{selectedOption.phone}</span>}
                {selectedOption.status && <span className={`u-rs-badge tone-${selectedOption.statusTone || 'muted'}`}>{selectedOption.status}</span>}
              </span>
              {triggerLine2 && (
                <span className="u-rs-row2">
                  {selectedOption.iccid && (
                    <code className="mono u-rs-iccid" title={selectedOption.iccid}>
                      {formatMiddleEllipsis(selectedOption.iccid)}
                    </code>
                  )}
                  {(selectedOption.badges || []).slice(0, 3).map((badge, index) => (
                    <span key={index} className="u-rs-pill">{badge}</span>
                  ))}
                  {(!selectedOption.badges || !selectedOption.badges.length) && selectedOption.secondary && (
                    <span className="u-rs-secondary">{selectedOption.secondary}</span>
                  )}
                </span>
              )}
            </span>
          </>
        ) : (
          <span className="u-rs-placeholder">{placeholder || t('Select…')}</span>
        )}
        <span className="u-rs-chevron" aria-hidden="true">{open ? '▴' : '▾'}</span>
      </button>

      {open && (() => {
        const popoverNode = (
          <div
            ref={popoverRef}
            className={`u-rs-popover ${portal ? 'is-portal' : ''}`.trim()}
            style={portal && portalStyle ? portalStyle : undefined}
          >
            {showSearch && (
              <div className="u-rs-search-wrap">
                <input
                  ref={searchRef}
                  type="search"
                  className="u-rs-search"
                  aria-label={t('Filter options')}
                  aria-controls={listboxId}
                  aria-activedescendant={activeDescendant}
                  placeholder={searchPlaceholder || t('Search nickname, phone, ICCID, carrier or host…')}
                  value={query}
                  onChange={event => {
                    const next = event.target.value
                    setQuery(next)
                    const nextFiltered = next ? options.filter(opt => matchesOption(opt, next)) : options
                    setActiveIndex(firstEnabledIndex(nextFiltered))
                  }}
                  onKeyDown={handleOpenKeyDown}
                />
              </div>
            )}
            <div ref={listRef} id={listboxId} role="listbox" tabIndex={-1} aria-label={ariaLabel} className="u-rs-listbox">
              {filtered.length === 0 ? (
                <div className="u-rs-empty">{t('No matching options')}</div>
              ) : (
                filtered.map((opt, idx) => {
                  const prevGroup = idx > 0 ? filtered[idx - 1].group : null
                  const showGroup = opt.group && opt.group !== prevGroup
                  const isSelected = String(opt.value) === String(value)
                  const hasRow2 = Boolean(opt.iccid || (opt.badges && opt.badges.length) || opt.secondary)
                  return (
                    <React.Fragment key={String(opt.value)}>
                      {showGroup && <div className="u-rs-group" role="presentation">{opt.group}</div>}
                      <div
                        id={`${baseId}-opt-${idx}`}
                        role="option"
                        aria-selected={isSelected}
                        aria-disabled={opt.disabled || undefined}
                        className={`u-rs-option ${isSelected ? 'is-selected' : ''} ${idx === activeIndex ? 'is-active' : ''} ${opt.disabled ? 'is-disabled' : ''}`}
                        onMouseEnter={() => { if (!opt.disabled) setActiveIndex(idx) }}
                        onMouseDown={event => event.preventDefault()}
                        onClick={() => commitOption(opt)}
                      >
                        <div className="u-rs-row1">
                          {opt.statusTone && <span className={`u-rs-dot tone-${opt.statusTone}`} aria-hidden="true" />}
                          <span className="u-rs-title">{opt.renderTitle || opt.title}</span>
                          {opt.phone && <span className="mono u-rs-phone">{opt.phone}</span>}
                          {opt.status && <span className={`u-rs-badge tone-${opt.statusTone || 'muted'}`}>{opt.status}</span>}
                        </div>
                        {hasRow2 && (
                          <div className="u-rs-row2">
                            {opt.iccid && (
                              <code className="mono u-rs-iccid" title={opt.iccid}>
                                ICCID {formatMiddleEllipsis(opt.iccid)}
                              </code>
                            )}
                            {(opt.badges || []).map((badge, bi) => (
                              <span key={bi} className="u-rs-pill">{badge}</span>
                            ))}
                            {opt.secondary && <span className="u-rs-secondary">{opt.secondary}</span>}
                          </div>
                        )}
                      </div>
                    </React.Fragment>
                  )
                })
              )}
            </div>
          </div>
        )
        return portal && typeof document !== 'undefined' ? createPortal(popoverNode, document.body) : popoverNode
      })()}
    </div>
  )
}
