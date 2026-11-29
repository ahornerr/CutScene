import React from 'react'
import {act, fireEvent, render, screen} from '@testing-library/react'
import SubtitlePanel from './SubtitlePanel'

const props = {
  selectedSubtitle: 0, onSubtitleChange: jest.fn(), streamsLoading: false, streamsError: null,
  subtitleOffsetMs: 0, onSubtitleOffsetChange: jest.fn(), listMode: 'full', listEntries: [], totalCount: 0,
  anchor: -1, selectionRange: {from: -1, to: -1}, onPick: jest.fn(), search: '', onSearchChange: jest.fn(),
  onClearSearch: jest.fn(), loading: false, error: null, listRef: null,
}

test('lists a clear format badge and prioritizes text formats ahead of PGS', () => {
  render(<SubtitlePanel {...props} streams={[
    {index: 0, language: 'English', displayTitle: 'Bitmap', codec: 'pgs', type: 'pgs'},
    {index: 1, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'},
    {index: 2, language: 'English', displayTitle: 'Signs', codec: 'ass', type: 'text'},
  ]}/>)
  fireEvent.mouseDown(screen.getByRole('combobox', {name: 'Subtitle track'}))
  const labels = screen.getAllByRole('option').map(option => option.getAttribute('aria-label'))
  expect(labels).toEqual([null, 'English (Dialogue)', 'English (Signs)', 'English (Bitmap)'])
  expect(screen.getByRole('option', {name: 'English (Dialogue)'})).toHaveAttribute('aria-describedby', 'subtitle-format-1')
})

test('windows large subtitle tracks and immediately mounts an off-window anchor', () => {
  const entries = Array.from({length: 500}, (_, idx) => ({
    start: idx * 1000,
    end: idx * 1000 + 800,
    text: `Line ${idx}`,
    _fullIdx: idx,
  }))
  const {rerender} = render(
    <SubtitlePanel
      {...props}
      streams={[{index: 0, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'}]}
      listEntries={entries}
      totalCount={entries.length}
    />
  )
  const mountedBefore = screen.getAllByRole('button').filter(btn => btn.hasAttribute('data-idx'))
  expect(mountedBefore.length).toBeGreaterThan(0)
  expect(mountedBefore.length).toBeLessThan(entries.length)
  expect(screen.getByText(/500 entries/)).toBeInTheDocument()

  // Jumping to an off-window anchor immediately mounts that row for scrollIntoView.
  rerender(
    <SubtitlePanel
      {...props}
      streams={[{index: 0, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'}]}
      listEntries={entries}
      totalCount={entries.length}
      anchor={420}
      selectionRange={{from: 420, to: 420}}
    />
  )
  expect(screen.getByText('Line 420')).toBeInTheDocument()
})

test('manual scrolling can move far away from an active anchor without snapping back', () => {
  const origRAF = window.requestAnimationFrame
  window.requestAnimationFrame = cb => { cb(0); return 1 }
  try {
    const entries = Array.from({length: 500}, (_, idx) => ({
      start: idx * 1000,
      end: idx * 1000 + 800,
      text: `Line ${idx}`,
      _fullIdx: idx,
    }))
    const onPick = jest.fn()
    const listRef = React.createRef()
    const {rerender} = render(
      <SubtitlePanel
        {...props}
        onPick={onPick}
        listRef={listRef}
        streams={[{index: 0, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'}]}
        listEntries={entries}
        totalCount={entries.length}
        anchor={5}
        selectionRange={{from: 5, to: 5}}
      />
    )
    expect(screen.getByText('Line 5')).toBeInTheDocument()

    // Scroll far down past the active anchor to browse or shift-select a distant cue.
    act(() => {
      listRef.current.scrollTop = 18000
      fireEvent.scroll(listRef.current)
    })

    expect(listRef.current.scrollTop).toBe(18000)
    expect(screen.getByText('Line 410')).toBeInTheDocument()
    expect(screen.queryByText('Line 5')).not.toBeInTheDocument()

    // Shift-clicking a distant row works without snapping back to row 5.
    fireEvent.click(screen.getByText('Line 410'), {shiftKey: true})
    expect(onPick).toHaveBeenCalledWith(410, true)

    // Returning from search mode with an active anchor still centers on that anchor.
    rerender(
      <SubtitlePanel
        {...props}
        onPick={onPick}
        listRef={listRef}
        listMode="search"
        streams={[{index: 0, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'}]}
        listEntries={[entries[300]]}
        totalCount={entries.length}
        anchor={5}
        selectionRange={{from: 5, to: 5}}
      />
    )
    rerender(
      <SubtitlePanel
        {...props}
        onPick={onPick}
        listRef={listRef}
        listMode="full"
        streams={[{index: 0, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'}]}
        listEntries={entries}
        totalCount={entries.length}
        anchor={300}
        selectionRange={{from: 300, to: 300}}
      />
    )
    expect(screen.getByText('Line 300')).toBeInTheDocument()
  } finally {
    window.requestAnimationFrame = origRAF
  }
})

test('measures tall variable-height rows and never renders an empty window near the bottom', () => {
  const origRAF = window.requestAnimationFrame
  const origGetRect = HTMLElement.prototype.getBoundingClientRect
  window.requestAnimationFrame = cb => { cb(0); return 1 }
  HTMLElement.prototype.getBoundingClientRect = function mockRect() {
    if (this.hasAttribute && this.hasAttribute('data-display-idx')) {
      return {top: 0, left: 0, right: 300, bottom: 120, width: 300, height: 120, x: 0, y: 0, toJSON: () => {}}
    }
    return origGetRect.call(this)
  }
  try {
    const entries = Array.from({length: 200}, (_, idx) => ({
      start: idx * 1000,
      end: idx * 1000 + 800,
      text: `Multiline ${idx}\nSecond line\nThird line`,
      _fullIdx: idx,
    }))
    const listRef = React.createRef()
    render(
      <SubtitlePanel
        {...props}
        listRef={listRef}
        streams={[{index: 0, language: 'English', displayTitle: 'Dialogue', codec: 'srt', type: 'text'}]}
        listEntries={entries}
        totalCount={entries.length}
      />
    )

    // Scroll to the bottom of a tall 120px/row list — far past 200 * 44px = 8800px.
    act(() => {
      listRef.current.scrollTop = 200 * 120
      fireEvent.scroll(listRef.current)
    })

    const mountedRows = screen.getAllByRole('button').filter(btn => btn.hasAttribute('data-idx'))
    expect(mountedRows.length).toBeGreaterThan(0)
    expect(screen.getByText(/Multiline 199/)).toBeInTheDocument()

    // Measured row heights (120px) are reflected in the top spacer when scrolled past measured rows.
    act(() => {
      listRef.current.scrollTop = 0
      fireEvent.scroll(listRef.current)
    })
    act(() => {
      // First 35 rows were measured at 120px each (4200px total). Scroll to row 33.
      listRef.current.scrollTop = 33 * 120
      fireEvent.scroll(listRef.current)
    })
    expect(screen.getByText(/Multiline 33/)).toBeInTheDocument()
    const topSpacer = listRef.current.querySelector('div[aria-hidden="true"]')
    expect(topSpacer).not.toBeNull()
    expect(parseInt(topSpacer.style.height, 10)).toBeGreaterThanOrEqual(5 * 120)
  } finally {
    window.requestAnimationFrame = origRAF
    HTMLElement.prototype.getBoundingClientRect = origGetRect
  }
})

