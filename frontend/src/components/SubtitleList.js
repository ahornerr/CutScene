import {memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState} from "react";
import {Box, IconButton, InputAdornment, TextField, Typography} from "@mui/material";
import StateMessage from "./StateMessage";
import {millisToDuration} from "../utils";
import {renderSubtitleMarkup, stripSubtitleMarkup} from "./subtitle-markup";

const WINDOW_THRESHOLD = 120
const ESTIMATED_ROW_HEIGHT = 44
const OVERSCAN_ROWS = 28
const DEFAULT_VIEWPORT_HEIGHT = 420
const SCROLL_UPDATE_THRESHOLD = 16

// Inline SVG icons — avoids adding @mui/icons-material as a dependency.
function SearchIcon(props) {
  return (
    <svg viewBox="0 0 24 24" width="1em" height="1em" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" {...props}>
      <circle cx="11" cy="11" r="7"/><path d="m21 21-4.3-4.3"/>
    </svg>
  )
}
function ClearIcon(props) {
  return (
    <svg viewBox="0 0 24 24" width="1em" height="1em" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" {...props}>
      <path d="M18 6 6 18M6 6l12 12"/>
    </svg>
  )
}

function buildRowOffsets(total, measuredHeights) {
  const offsets = new Float64Array(total + 1)
  let acc = 0
  for (let i = 0; i < total; i++) {
    offsets[i] = acc
    acc += measuredHeights.get(i) ?? ESTIMATED_ROW_HEIGHT
  }
  offsets[total] = acc
  return offsets
}

// Binary search for the row index spanning targetOffset. Always returns an
// index in [0, total - 1] (when total > 0) so start <= end even if scrollTop
// exceeds the estimated total height near the bottom of variable-height tracks.
function findRowIndexAtOffset(offsets, targetOffset) {
  const total = offsets.length - 1
  if (total <= 0 || targetOffset <= 0) return 0
  if (targetOffset >= offsets[total]) return total - 1

  let lo = 0
  let hi = total - 1
  while (lo < hi) {
    const mid = (lo + hi) >>> 1
    if (offsets[mid + 1] <= targetOffset) {
      lo = mid + 1
    } else {
      hi = mid
    }
  }
  return lo
}

function computeWindowRange(offsets, scrollTop, viewportHeight) {
  const total = offsets.length - 1
  if (total <= 0) return {start: 0, end: 0}
  const effectiveHeight = viewportHeight > 0 ? viewportHeight : DEFAULT_VIEWPORT_HEIGHT
  const firstVisible = findRowIndexAtOffset(offsets, scrollTop)
  const lastVisible = findRowIndexAtOffset(offsets, scrollTop + effectiveHeight)
  const start = Math.max(0, firstVisible - OVERSCAN_ROWS)
  const end = Math.min(total, Math.max(firstVisible + 1, lastVisible + 1) + OVERSCAN_ROWS)
  return {start, end}
}

function getMeasuredRowHeight(element) {
  const rectHeight = typeof element.getBoundingClientRect === 'function'
    ? element.getBoundingClientRect().height
    : 0
  if (rectHeight > 0) return rectHeight
  return element.offsetHeight > 0 ? element.offsetHeight : 0
}

// Subtitle list with search. Rows are focusable, keyboard-activatable buttons
// that support single selection (Enter/Space/click) and shift-range selection
// (Shift+click or Shift+Enter) in full-list mode. Large tracks are windowed so
// mounting and filtering thousands of cues stays responsive.
export default function SubtitleList({
  mode, entries, totalCount, anchor, selectionRange,
  onPick, search, onSearchChange, onClearSearch,
  loading, error, listRef,
}) {
  const isFull = mode === 'full'
  const shouldWindow = entries.length > WINDOW_THRESHOLD

  const containerRef = useRef(null)
  const rafRef = useRef(null)
  const rowHeightsRef = useRef(new Map())
  const prevEntriesRef = useRef(entries)
  const prevModeRef = useRef(mode)
  const prevTotalRef = useRef(totalCount)
  // Tracks the last anchor that full-list mode has already centered/acknowledged
  // so manual scrolling is never snapped back to an unchanged anchor.
  const lastFullAnchorRef = useRef(-1)
  const containerWidthRef = useRef(0)

  const [scrollTop, setScrollTop] = useState(0)
  const [viewportHeight, setViewportHeight] = useState(DEFAULT_VIEWPORT_HEIGHT)
  const [layoutVersion, setLayoutVersion] = useState(0)

  // Clear measured row heights synchronously when the displayed entry list changes
  // so stale measurements from a previous track or search filter are never reused.
  if (prevEntriesRef.current !== entries) {
    prevEntriesRef.current = entries
    rowHeightsRef.current = new Map()
  }

  const offsets = useMemo(() => {
    if (!shouldWindow) return null
    return buildRowOffsets(entries.length, rowHeightsRef.current)
    // layoutVersion intentionally triggers prefix-offset recomputation after DOM measurement.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [shouldWindow, entries, layoutVersion])

  useEffect(() => () => {
    if (rafRef.current != null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(rafRef.current)
    }
  }, [])

  const setMergedRef = useCallback((node) => {
    containerRef.current = node
    if (typeof listRef === 'function') {
      listRef(node)
    } else if (listRef && typeof listRef === 'object') {
      listRef.current = node
    }
    if (node) {
      if (node.clientHeight > 0) {
        setViewportHeight(node.clientHeight)
      }
      if (node.clientWidth > 0) {
        containerWidthRef.current = node.clientWidth
      }
    }
  }, [listRef])

  // Re-measure variable row heights if the scroll container's width changes
  // (e.g., viewport resize or theater mode toggle) and track viewport height.
  useEffect(() => {
    const node = containerRef.current
    if (!node || typeof ResizeObserver !== 'function') return
    const observer = new ResizeObserver(() => {
      const nextHeight = node.clientHeight
      const nextWidth = node.clientWidth
      if (nextHeight > 0) {
        setViewportHeight(prev => (prev !== nextHeight ? nextHeight : prev))
      }
      if (nextWidth > 0 && containerWidthRef.current > 0 && Math.abs(nextWidth - containerWidthRef.current) >= 1) {
        containerWidthRef.current = nextWidth
        rowHeightsRef.current.clear()
        setLayoutVersion(v => v + 1)
      } else if (nextWidth > 0) {
        containerWidthRef.current = nextWidth
      }
    })
    observer.observe(node)
    return () => observer.disconnect()
  }, [])

  const handleScroll = useCallback((event) => {
    if (!shouldWindow) return
    const fallbackScrollTop = event.currentTarget.scrollTop
    const fallbackHeight = event.currentTarget.clientHeight
    const apply = () => {
      rafRef.current = null
      const node = containerRef.current
      const nextScrollTop = node ? node.scrollTop : fallbackScrollTop
      const nextHeight = node ? node.clientHeight : fallbackHeight
      setScrollTop(prev => (
        nextScrollTop === 0 || Math.abs(prev - nextScrollTop) >= SCROLL_UPDATE_THRESHOLD
          ? nextScrollTop
          : prev
      ))
      if (nextHeight > 0) {
        setViewportHeight(prev => (prev !== nextHeight ? nextHeight : prev))
      }
    }
    if (typeof requestAnimationFrame === 'function') {
      if (rafRef.current == null) {
        let ranSync = false
        const id = requestAnimationFrame(() => {
          ranSync = true
          apply()
        })
        if (!ranSync) {
          rafRef.current = id
        }
      }
    } else {
      apply()
    }
  }, [shouldWindow])

  // Only override the scroll-derived window on the render where full-list mode
  // receives a new anchor (or returns from search mode with an active anchor)
  // so scrollIntoView can immediately find [data-idx=anchor], without fighting
  // subsequent manual scrolling.
  const isNewFullAnchor = isFull && anchor >= 0 && anchor < entries.length && anchor !== lastFullAnchorRef.current

  const windowRange = useMemo(() => {
    if (!shouldWindow || !offsets) {
      return {start: 0, end: entries.length}
    }
    const base = computeWindowRange(offsets, scrollTop, viewportHeight)
    if (isNewFullAnchor && (anchor < base.start || anchor >= base.end)) {
      const effectiveHeight = viewportHeight > 0 ? viewportHeight : DEFAULT_VIEWPORT_HEIGHT
      const targetTop = Math.max(0, offsets[anchor] - Math.floor(effectiveHeight / 2))
      return computeWindowRange(offsets, targetTop, effectiveHeight)
    }
    return base
  }, [shouldWindow, offsets, entries.length, scrollTop, viewportHeight, isNewFullAnchor, anchor])

  // Handle mode/track scroll resets and one-shot anchor recentering in layout
  // order so returning from search mode centers on the picked anchor rather than
  // getting overwritten back to 0, while leaving manual scrolling unconstrained.
  useLayoutEffect(() => {
    const modeChanged = prevModeRef.current !== mode
    const totalChanged = prevTotalRef.current !== totalCount
    prevModeRef.current = mode
    prevTotalRef.current = totalCount

    if (!isFull) {
      lastFullAnchorRef.current = -1
      if (modeChanged || totalChanged) {
        setScrollTop(0)
        if (containerRef.current) {
          containerRef.current.scrollTop = 0
        }
      }
      return
    }

    const validAnchor = anchor >= 0 && anchor < entries.length
    const anchorChanged = anchor !== lastFullAnchorRef.current
    lastFullAnchorRef.current = validAnchor ? anchor : -1

    if (shouldWindow && offsets && validAnchor && anchorChanged) {
      const currentScrollTop = modeChanged || totalChanged ? 0 : scrollTop
      const base = computeWindowRange(offsets, currentScrollTop, viewportHeight)
      if (anchor < base.start || anchor >= base.end) {
        const effectiveHeight = viewportHeight > 0 ? viewportHeight : DEFAULT_VIEWPORT_HEIGHT
        const targetTop = Math.max(0, offsets[anchor] - Math.floor(effectiveHeight / 2))
        setScrollTop(targetTop)
        if (containerRef.current) {
          containerRef.current.scrollTop = targetTop
        }
        return
      }
    }

    if (modeChanged || totalChanged) {
      setScrollTop(0)
      if (containerRef.current) {
        containerRef.current.scrollTop = 0
      }
    }
    // Intentionally omit scrollTop/viewportHeight/offsets from deps so manual
    // scrolling or row measurement never re-triggers anchor recentering.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mode, totalCount, isFull, shouldWindow, anchor, entries.length])

  // Measure rendered row heights after layout so variable-height multiline cues
  // use exact cumulative offsets instead of assuming fixed 44px rows.
  useLayoutEffect(() => {
    if (!shouldWindow || !offsets || !containerRef.current) return
    const container = containerRef.current
    const rows = container.querySelectorAll('button[data-display-idx]')
    if (!rows.length) return

    const currentScrollTop = container.scrollTop
    let changed = false
    let aboveDelta = 0

    for (let i = 0; i < rows.length; i++) {
      const row = rows[i]
      const displayIdx = Number(row.getAttribute('data-display-idx'))
      if (!Number.isInteger(displayIdx) || displayIdx < 0 || displayIdx >= entries.length) continue
      const measured = getMeasuredRowHeight(row)
      if (measured <= 0) continue
      const prevHeight = rowHeightsRef.current.get(displayIdx) ?? ESTIMATED_ROW_HEIGHT
      if (Math.abs(measured - prevHeight) >= 0.5) {
        rowHeightsRef.current.set(displayIdx, measured)
        changed = true
        if (currentScrollTop > 0 && offsets[displayIdx] < currentScrollTop) {
          aboveDelta += measured - prevHeight
        }
      }
    }

    if (changed) {
      if (aboveDelta !== 0 && container.scrollTop > 0) {
        const adjustedTop = Math.max(0, container.scrollTop + aboveDelta)
        container.scrollTop = adjustedTop
        setScrollTop(adjustedTop)
      }
      setLayoutVersion(v => v + 1)
    }
  }, [shouldWindow, offsets, entries.length, windowRange.start, windowRange.end])

  const visibleEntries = shouldWindow ? entries.slice(windowRange.start, windowRange.end) : entries
  const topSpacerHeight = shouldWindow && offsets ? offsets[windowRange.start] : 0
  const bottomSpacerHeight = shouldWindow && offsets ? Math.max(0, offsets[entries.length] - offsets[windowRange.end]) : 0

  return (
    <Box sx={{display: 'flex', flexDirection: 'column', minHeight: 0, flex: 1}}>
      <TextField
        fullWidth
        variant="outlined"
        size="small"
        placeholder="Search subtitles…"
        label="Search subtitles"
        value={search}
        onChange={e => onSearchChange(e.target.value)}
        InputProps={{
          startAdornment: <InputAdornment position="start"><SearchIcon sx={{color: 'text.secondary', fontSize: 18}}/></InputAdornment>,
          endAdornment: search ? (
            <InputAdornment position="end">
              <IconButton
                aria-label="Clear search"
                size="small"
                edge="end"
                onClick={onClearSearch}
              >
                <ClearIcon sx={{fontSize: 18}}/>
              </IconButton>
            </InputAdornment>
          ) : null,
        }}
        sx={{mt: 1.25}}
      />

      <Box
        aria-live="polite"
        aria-busy={loading || undefined}
        className="cs-scroll"
        ref={setMergedRef}
        onScroll={handleScroll}
        sx={{
          mt: 1, flex: 1, minHeight: {xs: 280, sm: 240}, maxHeight: {xs: '48vh', md: '42vh'},
          overflowY: 'auto',
          border: '1px solid rgba(255,255,255,0.08)',
          borderRadius: 1.5,
          backgroundColor: 'rgba(0,0,0,0.18)',
        }}
      >
        {loading ? (
          <StateMessage variant="loading" title="Loading subtitles…" live/>
        ) : error ? (
          <StateMessage variant="error" title="Couldn’t load subtitles for this track." live/>
        ) : entries.length === 0 ? (
          <StateMessage
            variant="empty"
            title={isFull ? 'No subtitle entries.' : 'No matching subtitles.'}
            hint={isFull ? undefined : 'Try a different search term.'}
          />
        ) : (
          <>
            {topSpacerHeight > 0 && <div aria-hidden="true" style={{height: topSpacerHeight}}/>}
            {visibleEntries.map((entry, sliceIdx) => {
              const displayIdx = windowRange.start + sliceIdx
              const fullIdx = isFull ? displayIdx : entry._fullIdx
              const selected = isFull && fullIdx >= selectionRange.from && fullIdx <= selectionRange.to
              return (
                <SubtitleRow
                  key={fullIdx}
                  entry={entry}
                  selected={selected}
                  isAnchor={isFull && fullIdx === anchor}
                  isFull={isFull}
                  displayIdx={displayIdx}
                  fullIdx={fullIdx}
                  onPick={onPick}
                  onClearSearch={onClearSearch}
                />
              )
            })}
            {bottomSpacerHeight > 0 && <div aria-hidden="true" style={{height: bottomSpacerHeight}}/>}
          </>
        )}
      </Box>

      <Typography variant="caption" sx={{color: 'text.disabled', mt: 0.75, px: 0.5}}>
        {isFull
          ? `${totalCount} entries · Enter or click sets clip range · Shift+Enter extends`
          : `${entries.length} of ${totalCount} matching`}
      </Typography>
    </Box>
  )
}

const SubtitleRow = memo(function SubtitleRow({entry, selected, isAnchor, isFull, displayIdx, fullIdx, onPick, onClearSearch}) {
  const plainText = entry._plainText ?? stripSubtitleMarkup(entry.text)
  const timestamp = entry._formattedStart ?? millisToDuration(entry.start)
  const className = `cs-focusable cs-sub-row${selected ? ' cs-sub-row--selected' : ''}${isAnchor ? ' cs-sub-row--anchor' : ''}`

  return (
    <button
      type="button"
      onClick={e => onPick(fullIdx, e.shiftKey)}
      onKeyDown={e => {
        if (e.key === 'Enter' || e.key === ' ') {
          if (e.shiftKey && isFull) {
            e.preventDefault()
            onPick(fullIdx, true)
          }
          // non-shift: let native activation fire onClick
        } else if (e.key === 'Escape' && !isFull) {
          onClearSearch()
        }
      }}
      data-idx={fullIdx}
      data-display-idx={displayIdx}
      aria-pressed={selected}
      aria-label={`Subtitle at ${timestamp}: ${plainText}${selected ? ', selected' : ''}`}
      className={className}
    >
      <span className="cs-sub-time">{timestamp}</span>
      <span className="cs-sub-text">{renderSubtitleMarkup(entry.text)}</span>
    </button>
  )
})
