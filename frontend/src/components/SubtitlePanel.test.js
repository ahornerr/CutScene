import React from 'react'
import {fireEvent, render, screen} from '@testing-library/react'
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
