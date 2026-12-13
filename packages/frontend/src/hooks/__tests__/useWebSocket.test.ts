import { beforeEach, describe, it, expect } from 'vitest'
import type { DeltaMessage, Entity } from '../../types/common'
import { useFlightStore } from '../../stores/flightStore'
import {
  backoffDelay,
  bufferDelta,
  buildProtocols,
  flushDeltas,
  type PendingDeltas,
} from '../useWebSocket'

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
