import React, { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { useI18n } from '../i18n.jsx'

const useIsomorphicLayoutEffect = typeof window !== 'undefined' ? useLayoutEffect : useEffect

const activePopovers = new Set()

function dismissOtherPopovers(keepId) {
  for (const entry of activePopovers) {
    if (entry.id !== keepId) {
      entry.close()
    }
  }
}

export default function InfoPopover({
  ariaLabel,
  title = '',
  items = [],
  children,
  className = '',
  triggerLabel = 'ℹ',
  compact = false,
}) {
  const { t } = useI18n()
  const baseId = useId()
  const panelId = `${baseId}-panel`
  const triggerRef = useRef(null)
  const panelRef = useRef(null)
  const closeTimerRef = useRef(null)
  const pointerTypeRef = useRef('')
  const lastTouchTsRef = useRef(0)

  const [hoverOpen, setHoverOpen] = useState(false)
  const [pinned, setPinned] = useState(false)
  const [coords, setCoords] = useState({ top: -9999, left: -9999, ready: false })

  const open = hoverOpen || pinned

  const clearCloseTimer = useCallback(() => {
    if (closeTimerRef.current) {
      clearTimeout(closeTimerRef.current)
      closeTimerRef.current = null
    }
  }, [])

  const closeAll = useCallback((restoreFocus = false) => {
    clearCloseTimer()
    setHoverOpen(false)
    setPinned(false)
    if (restoreFocus) {
      requestAnimationFrame(() => triggerRef.current?.focus())
    }
  }, [clearCloseTimer])

  useEffect(() => {
    const entry = { id: baseId, close: () => closeAll(false) }
    activePopovers.add(entry)
    return () => {
      clearCloseTimer()
      activePopovers.delete(entry)
    }
  }, [baseId, clearCloseTimer, closeAll])

  const updatePosition = useCallback(() => {
    const triggerEl = triggerRef.current
    const panelEl = panelRef.current
    if (!triggerEl || !panelEl) return
    const rect = triggerEl.getBoundingClientRect()
    const panelRect = panelEl.getBoundingClientRect()
    const vw = window.innerWidth || 1280
    const vh = window.innerHeight || 800
    const margin = 8
    const gap = 6
    const width = Math.min(panelRect.width || 300, vw - margin * 2)
    const height = Math.min(panelRect.height || 180, vh - margin * 2)

    let left = rect.left
    if (left + width > vw - margin) {
      left = Math.max(margin, rect.right - width)
    }
    left = Math.max(margin, Math.min(left, vw - width - margin))

    const spaceBelow = vh - rect.bottom - margin
    const spaceAbove = rect.top - margin
    let top
    if (spaceBelow >= height + gap || spaceBelow >= spaceAbove) {
      top = Math.min(rect.bottom + gap, vh - height - margin)
    } else {
      top = Math.max(margin, rect.top - height - gap)
    }
    setCoords({ top: Math.round(top), left: Math.round(left), ready: true })
  }, [])

  useIsomorphicLayoutEffect(() => {
    if (!open) {
      setCoords(prev => (prev.ready ? { ...prev, ready: false } : prev))
      return undefined
    }
    updatePosition()
    return undefined
  }, [open, updatePosition, title, items, children])

  useEffect(() => {
    if (!open) return undefined
    const onPointerDown = event => {
      const target = event.target
      if (triggerRef.current?.contains(target) || panelRef.current?.contains(target)) {
        return
      }
      closeAll(false)
    }
    const onKeyDown = event => {
      if (event.key === 'Escape') {
        event.preventDefault()
        event.stopPropagation()
        closeAll(true)
      }
    }
    const onScrollOrResize = event => {
      if (event.type === 'scroll') {
        const target = event.target
        if (panelRef.current?.contains(target)) {
          return
        }
        const isAncestorScroll =
          target === document ||
          target === window ||
          (target instanceof Element && triggerRef.current && target.contains(triggerRef.current))
        if (!isAncestorScroll) {
          return
        }
      }
      closeAll(false)
    }
    document.addEventListener('pointerdown', onPointerDown, true)
    document.addEventListener('keydown', onKeyDown, true)
    window.addEventListener('scroll', onScrollOrResize, true)
    window.addEventListener('resize', onScrollOrResize)
    return () => {
      document.removeEventListener('pointerdown', onPointerDown, true)
      document.removeEventListener('keydown', onKeyDown, true)
      window.removeEventListener('scroll', onScrollOrResize, true)
      window.removeEventListener('resize', onScrollOrResize)
    }
  }, [open, closeAll])

  const scheduleHoverClose = () => {
    clearCloseTimer()
    closeTimerRef.current = setTimeout(() => {
      setHoverOpen(false)
    }, 150)
  }

  const isRecentTouch = () =>
    pointerTypeRef.current === 'touch' || (lastTouchTsRef.current > 0 && Date.now() - lastTouchTsRef.current < 600)

  const handleMouseEnter = () => {
    if (isRecentTouch()) return
    clearCloseTimer()
    dismissOtherPopovers(baseId)
    setHoverOpen(true)
  }

  const handleMouseLeave = () => {
    if (isRecentTouch()) return
    scheduleHoverClose()
  }

  const handleClick = event => {
    event.stopPropagation()
    clearCloseTimer()
    if (pointerTypeRef.current === 'touch') {
      lastTouchTsRef.current = Date.now()
    }
    if (!pinned) {
      dismissOtherPopovers(baseId)
      setPinned(true)
      setHoverOpen(false)
    } else {
      closeAll(false)
    }
  }

  const visibleItems = Array.isArray(items)
    ? items.filter(item => item && item.value !== undefined && item.value !== null && String(item.value).trim() !== '')
    : []

  if (!visibleItems.length && !children) {
    return null
  }

  const resolvedAriaLabel = ariaLabel || t('Technical details')

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className={`u-info-trigger ${open ? 'is-open' : ''} ${pinned ? 'is-pinned' : ''} ${compact ? 'is-compact' : ''} ${className}`.trim()}
        aria-label={resolvedAriaLabel}
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        aria-haspopup="dialog"
        title={resolvedAriaLabel}
        onPointerDown={e => {
          if (e.pointerType) {
            pointerTypeRef.current = e.pointerType
            lastTouchTsRef.current = e.pointerType === 'touch' ? Date.now() : 0
          }
        }}
        onPointerEnter={e => {
          if (e.pointerType) {
            pointerTypeRef.current = e.pointerType
            lastTouchTsRef.current = e.pointerType === 'touch' ? Date.now() : 0
          }
        }}
        onPointerLeave={e => {
          if (e.pointerType && e.pointerType !== 'touch') {
            pointerTypeRef.current = e.pointerType
            lastTouchTsRef.current = 0
          }
        }}
        onMouseEnter={handleMouseEnter}
        onMouseLeave={handleMouseLeave}
        onClick={handleClick}
      >
        <span aria-hidden="true">{triggerLabel}</span>
      </button>
      {open && typeof document !== 'undefined' && createPortal(
        <div
          ref={panelRef}
          id={panelId}
          role="dialog"
          aria-label={title || resolvedAriaLabel}
          className={`u-info-popover-panel ${coords.ready ? 'is-ready' : ''}`}
          style={{ top: coords.top, left: coords.left }}
          onMouseEnter={() => {
            if (pointerTypeRef.current !== 'touch') clearCloseTimer()
          }}
          onMouseLeave={handleMouseLeave}
          onClick={e => e.stopPropagation()}
        >
          {title && (
            <div className="u-info-popover-head">
              <strong>{title}</strong>
              {pinned && (
                <button
                  type="button"
                  className="u-info-popover-close"
                  aria-label={t('Close')}
                  onClick={() => closeAll(true)}
                >
                  ×
                </button>
              )}
            </div>
          )}
          {visibleItems.length > 0 && (
            <dl className="u-info-popover-rows">
              {visibleItems.map((item, idx) => (
                <div key={`${item.label || idx}-${idx}`} className="u-info-popover-row">
                  <dt>{item.label}</dt>
                  <dd className={item.mono ? 'mono' : ''}>{item.value}</dd>
                </div>
              ))}
            </dl>
          )}
          {children}
        </div>,
        document.body,
      )}
    </>
  )
}
