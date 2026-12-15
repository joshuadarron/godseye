import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, it, expect, vi } from 'vitest'
import type { DeltaMessage, Entity } from '../../types/common'
import { useConflictStore } from '../../stores/conflictStore'
import { useFlightStore } from '../../stores/flightStore'
import {
  RESYNC_WINDOW_MS,
  backoffDelay,
  bufferDelta,
  buildProtocols,
  flushDeltas,
  useWebSocket,
  type PendingDeltas,
} from '../useWebSocket'

vi.mock('../../config', () => ({ config: { wsUrl: 'ws://test/ws' } }))

function entity(id: string): Entity {
  return { id, lat: 0, lng: 0 }
}

function delta(layer: string, action: 'upsert' | 'remove', ...ids: string[]): DeltaMessage {
  return { layer, action, entities: ids.map(entity) }
}

describe('bufferDelta', () => {
  it('keeps one change per entity however many messages arrive', () => {
    // A hidden tab can receive messages for hours without a flush.
    const pending: PendingDeltas = new Map()
    for (let i = 0; i < 1_000; i++) {
      bufferDelta(pending, delta('satellites', 'upsert', 'a', 'b'))
    }

    expect(pending.get('satellites')!.size).toBe(2)
  })

  it('keeps the newest version of an entity', () => {
    const pending: PendingDeltas = new Map()
    bufferDelta(pending, delta('flights', 'upsert', 'a'))
    bufferDelta(pending, {
      layer: 'flights',
      action: 'upsert',
      entities: [{ id: 'a', lat: 5, lng: 6 }],
    })

    expect(pending.get('flights')!.get('a')!.entity).toEqual({ id: 'a', lat: 5, lng: 6 })
  })

  it('keeps layers separate when ids collide', () => {
    const pending: PendingDeltas = new Map()
    bufferDelta(pending, delta('flights', 'upsert', 'a'))
    bufferDelta(pending, delta('vessels', 'remove', 'a'))

    expect(pending.get('flights')!.get('a')!.action).toBe('upsert')
    expect(pending.get('vessels')!.get('a')!.action).toBe('remove')
  })
})

describe('flushDeltas', () => {
  beforeEach(() => useFlightStore.getState().clear())

  const storedIds = () => [...useFlightStore.getState().entities.keys()]

  it('applies upserts and removes, then empties the buffer', () => {
    const pending: PendingDeltas = new Map()
    bufferDelta(pending, delta('flights', 'upsert', 'a', 'b'))
    flushDeltas(pending)
    expect(storedIds()).toEqual(['a', 'b'])

    bufferDelta(pending, delta('flights', 'remove', 'a'))
    flushDeltas(pending)
    expect(storedIds()).toEqual(['b'])
    expect(pending.size).toBe(0)
  })

  it('keeps an entity that was removed and then came back', () => {
    const pending: PendingDeltas = new Map()
    bufferDelta(pending, delta('flights', 'upsert', 'a'))
    bufferDelta(pending, delta('flights', 'remove', 'a'))
    bufferDelta(pending, delta('flights', 'upsert', 'a'))
    flushDeltas(pending)

    expect(storedIds()).toEqual(['a'])
  })

  it('updates a store once per action, not once per message', () => {
    const pending: PendingDeltas = new Map()
    bufferDelta(pending, delta('flights', 'upsert', 'a'))
    bufferDelta(pending, delta('flights', 'upsert', 'b'))
    flushDeltas(pending)

    expect(useFlightStore.getState().version).toBe(1)
  })

  it('ignores a layer with no store', () => {
    const pending: PendingDeltas = new Map()
    bufferDelta(pending, delta('trains', 'upsert', 'a'))

    expect(() => flushDeltas(pending)).not.toThrow()
    expect(pending.size).toBe(0)
  })
})

describe('useWebSocket reconnecting', () => {
  /** Stands in for the browser's WebSocket; the newest one is sockets.at(-1). */
  class FakeSocket {
    static readonly OPEN = 1
    onopen?: () => void
    onclose?: () => void
    onmessage?: (event: { data: string }) => void
    constructor() {
      sockets.push(this)
    }
    close() {
      this.onclose?.()
    }
  }
  let sockets: FakeSocket[] = []

  const open = () => act(() => sockets.at(-1)!.onopen!())
  const receive = (msg: DeltaMessage) =>
    act(() => {
      sockets.at(-1)!.onmessage!({ data: JSON.stringify(msg) })
      vi.advanceTimersByTime(50)
    })
  const ids = (store: typeof useFlightStore | typeof useConflictStore) => [
    ...store.getState().entities.keys(),
  ]

  beforeEach(() => {
    sockets = []
    useFlightStore.getState().clear()
    useConflictStore.getState().clear()
    vi.useFakeTimers()
    vi.stubGlobal('WebSocket', FakeSocket)
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('drops entities that went away while disconnected, and keeps the rest', () => {
    const { unmount } = renderHook(() => useWebSocket())
    open()
    receive(delta('flights', 'upsert', 'stays', 'landed'))
    receive(delta('conflicts', 'upsert', 'expired'))
    act(() => vi.advanceTimersByTime(RESYNC_WINDOW_MS))

    act(() => {
      sockets.at(-1)!.close()
      vi.advanceTimersByTime(backoffDelay(0))
    })
    expect(sockets).toHaveLength(2)
    open()
    receive(delta('flights', 'upsert', 'stays', 'new'))

    // Nothing disappears until the server has had time to resend everything.
    expect(ids(useFlightStore)).toEqual(['stays', 'landed', 'new'])
    act(() => vi.advanceTimersByTime(RESYNC_WINDOW_MS))

    expect(ids(useFlightStore)).toEqual(['stays', 'new'])
    expect(ids(useConflictStore)).toEqual([])
    unmount()
  })

  it('does not drop anything when the connection closes before the window ends', () => {
    const { unmount } = renderHook(() => useWebSocket())
    open()
    receive(delta('flights', 'upsert', 'a'))
    act(() => vi.advanceTimersByTime(RESYNC_WINDOW_MS))

    act(() => {
      sockets.at(-1)!.close()
      vi.advanceTimersByTime(backoffDelay(0))
    })
    open()
    act(() => {
      sockets.at(-1)!.close()
      vi.advanceTimersByTime(RESYNC_WINDOW_MS)
    })

    expect(ids(useFlightStore)).toEqual(['a'])
    unmount()
  })
})

describe('backoffDelay', () => {
  it('doubles each attempt starting at one second', () => {
    expect(backoffDelay(0)).toBe(1_000)
    expect(backoffDelay(1)).toBe(2_000)
    expect(backoffDelay(2)).toBe(4_000)
    expect(backoffDelay(3)).toBe(8_000)
    expect(backoffDelay(4)).toBe(16_000)
  })

  it('clamps at thirty seconds', () => {
    // Without the clamp the delay would grow unbounded and a tab left open
    // overnight would effectively never reconnect.
    expect(backoffDelay(5)).toBe(30_000)
    expect(backoffDelay(10)).toBe(30_000)
    expect(backoffDelay(100)).toBe(30_000)
  })
})

describe('buildProtocols', () => {
  it('embeds the access token when signed in', () => {
    expect(buildProtocols('tok3n')).toEqual(['godseye.v1.tok3n'])
  })

  it('falls back to the bare protocol when anonymous', () => {
    expect(buildProtocols(null)).toEqual(['godseye.v1'])
  })

  it('treats an empty token as anonymous', () => {
    expect(buildProtocols('')).toEqual(['godseye.v1'])
  })
})
