import React from 'react'
import {act, render, screen} from '@testing-library/react'
import PlayerPane from './PlayerPane'

let latestErrorHandler = null

jest.mock('react-player', () => {
  const React = require('react')
  return {
    __esModule: true,
    default: ({url, playing, muted, onError}) => {
      latestErrorHandler = onError
      return React.createElement(
        'div',
        {'data-testid': 'react-player', 'data-url': url, 'data-playing': String(playing), 'data-muted': String(muted)},
        React.createElement('video', {'data-testid': 'mock-video', muted})
      )
    },
  }
})

beforeEach(() => {
  latestErrorHandler = null
})

test('autoPlay starts unmuted with audio and falls back to muted only on NotAllowedError', () => {
  const onError = jest.fn()
  const {rerender} = render(
    <PlayerPane
      playerUrl="/preview/C/00:00:12/00:00:18?mediaId=303&partId=404&subtitle=2"
      autoPlay
      onError={onError}
      onReady={jest.fn()}
      onApplyPreview={jest.fn()}
      onToggleTheater={jest.fn()}
    />
  )

  const player = screen.getByTestId('react-player')
  expect(player).toHaveAttribute('data-playing', 'true')
  expect(player).toHaveAttribute('data-muted', 'false')

  const video = screen.getByTestId('mock-video')
  video.play = jest.fn().mockResolvedValue(undefined)

  // Simulate browser blocking unmuted autoplay.
  const notAllowed = Object.assign(new Error('play() failed because the user did not interact'), {name: 'NotAllowedError'})
  act(() => {
    latestErrorHandler(notAllowed)
  })

  expect(onError).not.toHaveBeenCalled()
  expect(screen.getByTestId('react-player')).toHaveAttribute('data-muted', 'true')
  expect(video.muted).toBe(true)
  expect(video.play).toHaveBeenCalledTimes(1)

  // A subsequent real media error still propagates to onError.
  const mediaErr = Object.assign(new Error('network error'), {name: 'MediaError'})
  act(() => {
    latestErrorHandler(mediaErr)
  })
  expect(onError).toHaveBeenCalledWith(mediaErr)

  // Loading a new preview URL resets muted fallback back to unmuted.
  rerender(
    <PlayerPane
      playerUrl="/preview/C/00:00:20/00:00:26?mediaId=303&partId=404&subtitle=2"
      autoPlay
      onError={onError}
      onReady={jest.fn()}
      onApplyPreview={jest.fn()}
      onToggleTheater={jest.fn()}
    />
  )
  expect(screen.getByTestId('react-player')).toHaveAttribute('data-muted', 'false')
})
