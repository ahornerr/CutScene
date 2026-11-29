import {memo, useCallback, useEffect, useMemo, useRef, useState} from "react";
import {Box, IconButton, InputAdornment, TextField, Typography} from "@mui/material";
import StateMessage from "./StateMessage";
import {millisToDuration} from "../utils";
import {renderSubtitleMarkup, stripSubtitleMarkup} from "./subtitle-markup";

const WINDOW_THRESHOLD = 120
const ESTIMATED_ROW_HEIGHT = 44
const OVERSCAN_ROWS = 28
const DEFAULT_VIEWPORT_HEIGHT = 420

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

function computeWindowRange(total, scrollTop, viewportHeight) {
  const effectiveHeight = viewportHeight > 0 ? viewportHeight : DEFAULT_VIEWPORT_HEIGHT
  const visibleCount = Math.max(12, Math.ceil(effectiveHeight / ESTIMATED_ROW_HEIGHT))
  const firstVisible = Math.max(0, Math.floor(scrollTop / ESTIMATED_ROW_HEIGHT))
  const start = Math.max(0, firstVisible - OVERSCAN_ROWS)
  const end = Math.min(total, firstVisible + visibleCount + OVERSCAN_ROWS)
  return {start, end}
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
  const [scrollTop, setScrollTop] = useState(0)
  const [viewportHeight, setViewportHeight] = useState(DEFAULT_VIEWPORT_HEIGHT)

  // Reset scroll offset when switching between full list and search results or
  // when a new track loads.
  const prevModeRef = useRef(mode)
  const prevTotalRef = useRef(totalCount)
  useEffect(() => {
    if (prevModeRef.current !== mode || prevTotalRef.current !== totalCount) {
      prevModeRef.current = mode
      prevTotalRef.current = totalCount
      setScrollTop(0)
      if (containerRef.current) {
        containerRef.current.scrollTop = 0
      }
    }
  }, [mode, totalCount])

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
    if (node && node.clientHeight > 0) {
      setViewportHeight(node.clientHeight)
    }
  }, [listRef])

  const handleScroll = useCallback((event) => {
    if (!shouldWindow) return
    const target = event.currentTarget
    const nextScrollTop = target.scrollTop
    const nextHeight = target.clientHeight
    const apply = () => {
      rafRef.current = null
      setScrollTop(prev => (Math.abs(prev - nextScrollTop) >= ESTIMATED_ROW_HEIGHT ? nextScrollTop : prev))
      if (nextHeight > 0) {
        setViewportHeight(prev => (prev !== nextHeight ? nextHeight : prev))
      }
    }
    if (typeof requestAnimationFrame === 'function') {
      if (rafRef.current == null) {
        rafRef.current = requestAnimationFrame(apply)
      }
    } else {
      apply()
    }
  }, [shouldWindow])

  // When an anchor is chosen in full-list mode (for example after picking a
  // search match), keep the window centered on the anchor on the very render
  // that activates it so scrollIntoView can always locate [data-idx=anchor].
  const windowRange = useMemo(() => {
    if (!shouldWindow) {
      return {start: 0, end: entries.length}
    }
    const base = computeWindowRange(entries.length, scrollTop, viewportHeight)
    if (isFull && anchor >= 0 && anchor < entries.length && (anchor < base.start || anchor >= base.end)) {
      const effectiveHeight = viewportHeight > 0 ? viewportHeight : DEFAULT_VIEWPORT_HEIGHT
      const visibleCount = Math.max(12, Math.ceil(effectiveHeight / ESTIMATED_ROW_HEIGHT))
      const start = Math.max(0, anchor - OVERSCAN_ROWS)
      const end = Math.min(entries.length, anchor + visibleCount + OVERSCAN_ROWS)
      return {start, end}
    }
    return base
  }, [shouldWindow, entries.length, scrollTop, viewportHeight, isFull, anchor])

  // Keep scroll state in sync after jumping to an off-window anchor.
  useEffect(() => {
    if (!shouldWindow || !isFull || anchor < 0 || anchor >= entries.length) return
    const base = computeWindowRange(entries.length, scrollTop, viewportHeight)
    if (anchor < base.start || anchor >= base.end) {
      const targetTop = Math.max(0, anchor * ESTIMATED_ROW_HEIGHT - Math.floor((viewportHeight || DEFAULT_VIEWPORT_HEIGHT) / 2))
      setScrollTop(targetTop)
      if (containerRef.current) {
        containerRef.current.scrollTop = targetTop
      }
    }
  }, [shouldWindow, isFull, anchor, entries.length, scrollTop, viewportHeight])

  const visibleEntries = shouldWindow ? entries.slice(windowRange.start, windowRange.end) : entries
  const topSpacerHeight = shouldWindow ? windowRange.start * ESTIMATED_ROW_HEIGHT : 0
  const bottomSpacerHeight = shouldWindow ? Math.max(0, entries.length - windowRange.end) * ESTIMATED_ROW_HEIGHT : 0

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

const SubtitleRow = memo(function SubtitleRow({entry, selected, isAnchor, isFull, fullIdx, onPick, onClearSearch}) {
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
      aria-pressed={selected}
      aria-label={`Subtitle at ${timestamp}: ${plainText}${selected ? ', selected' : ''}`}
      className={className}
    >
      <span className="cs-sub-time">{timestamp}</span>
      <span className="cs-sub-text">{renderSubtitleMarkup(entry.text)}</span>
    </button>
  )
})
