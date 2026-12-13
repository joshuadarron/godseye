import { useEffect, useRef, useState, useCallback } from 'react'
import type { DeltaMessage, Entity } from '../types/common'
import { entityRegistry } from '../stores/entityRegistry'
import { useAuthStore } from '../stores/authStore'
import { config } from '../config'
import { useConnectionStore } from '../stores/connectionStore'

// Ensure stores are registered before the hook runs.
import '../stores/flightStore'
import '../stores/satelliteStore'
import '../stores/vesselStore'
import '../stores/earthquakeStore'
import '../stores/conflictStore'

export type ConnectionStatus = 'connecting' | 'connected' | 'disconnected'

const MAX_BACKOFF_MS = 30_000

// Module-level WebSocket reference for use outside React components.
let activeWs: WebSocket | null = null

/** Send a raw string message over the active WebSocket connection. */
export function sendMessage(data: string): void {
  if (activeWs && activeWs.readyState === WebSocket.OPEN) {
    activeWs.send(data)
  }
}

/** The latest change to each entity since the last flush, by layer, then id. */
export type PendingDeltas = Map<
  string,
  Map<string, { action: DeltaMessage['action']; entity: Entity }>
>

/**
 * Adds a message to the pending changes, replacing any earlier change to the
 * same entity. Browsers pause animation frames in a hidden tab, so flushes can
 * stop for hours. Keeping one change per entity bounds what builds up meanwhile,
 * and keeps a remove and a later upsert of one entity in the right order.
 */
export function bufferDelta(pending: PendingDeltas, msg: DeltaMessage): void {
  let layer = pending.get(msg.layer)
  if (!layer) {
    layer = new Map()
    pending.set(msg.layer, layer)
  }
  for (const entity of msg.entities) {
    layer.set(entity.id, { action: msg.action, entity })
  }
}

/** Applies the pending changes to their stores, then empties the buffer. */
export function flushDeltas(pending: PendingDeltas): void {
  for (const [layer, changes] of pending) {
    const store = entityRegistry.get(layer)
    if (!store) continue

    const upserts: Entity[] = []
    const removes: Entity[] = []
    for (const { action, entity } of changes.values()) {
      if (action === 'upsert') {
        upserts.push(entity)
      } else {
        removes.push(entity)
      }
    }

    const { processDeltas } = store.getState()
    if (upserts.length > 0) processDeltas(upserts, 'upsert')
    if (removes.length > 0) processDeltas(removes, 'remove')
  }
  pending.clear()
}

/** Exponential reconnect delay, doubling per attempt up to MAX_BACKOFF_MS. */
export function backoffDelay(retries: number): number {
  return Math.min(1000 * 2 ** retries, MAX_BACKOFF_MS)
}

/**
 * Builds the WebSocket subprotocols carrying the access token. The token rides
 * in the subprotocol rather than a query parameter so it stays out of server
 * access logs.
 */
export function buildProtocols(token: string | null): string[] {
  return token ? [`godseye.v1.${token}`] : ['godseye.v1']
}

export function useWebSocket() {
  const [status, setStatus] = useState<ConnectionStatus>('disconnected')
  const [lastMessage, setLastMessage] = useState<DeltaMessage | null>(null)
  const wsRef = useRef<WebSocket | null>(null)
  const retriesRef = useRef(0)
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const unmountedRef = useRef(false)

  // rAF batching: buffer incoming changes and flush once per frame.
  const pendingRef = useRef<PendingDeltas>(new Map())
  const lastMessageRef = useRef<DeltaMessage | null>(null)
  const rafRef = useRef(0)

  const flush = useCallback(() => {
    rafRef.current = 0
    flushDeltas(pendingRef.current)
    setLastMessage(lastMessageRef.current)
  }, [])

  const connect = useCallback(() => {
    const baseUrl = config.wsUrl
    if (!baseUrl) return

    // Use subprotocol for auth: godseye.v1.TOKEN, or godseye.v1 if anonymous.
    const accessToken = useAuthStore.getState().accessToken
    const protocols = buildProtocols(accessToken)

    setStatus('connecting')
    useConnectionStore.getState().setStatus('connecting')
    const ws = new WebSocket(baseUrl, protocols)
    wsRef.current = ws
    activeWs = ws

    ws.onopen = () => {
      setStatus('connected')
      useConnectionStore.getState().setStatus('connected')
      retriesRef.current = 0
    }

    ws.onmessage = (event: MessageEvent) => {
      try {
        const msg = JSON.parse(event.data as string) as DeltaMessage
        bufferDelta(pendingRef.current, msg)
        lastMessageRef.current = msg
        if (!rafRef.current) {
          rafRef.current = requestAnimationFrame(flush)
        }
      } catch {
        // ignore malformed messages
      }
    }

    ws.onclose = () => {
      setStatus('disconnected')
      useConnectionStore.getState().setStatus('disconnected')
      activeWs = null

      // Cleanup closes the socket, which fires this handler. Without the guard
      // we would schedule a reconnect after the cleanup already cleared the
      // timer, leaking a timer that nothing will ever cancel.
      if (unmountedRef.current) return
      scheduleReconnect()
    }

    ws.onerror = () => {
      ws.close()
    }
  }, [flush])

  const scheduleReconnect = useCallback(() => {
    const delay = backoffDelay(retriesRef.current)
    retriesRef.current += 1
    timerRef.current = setTimeout(() => {
      connect()
    }, delay)
  }, [connect])

  useEffect(() => {
    // Reset on every mount, not just the first — StrictMode mounts, unmounts,
    // then remounts, and a stale `true` here would kill reconnects for good.
    unmountedRef.current = false
    connect()

    return () => {
      unmountedRef.current = true
      if (timerRef.current) clearTimeout(timerRef.current)
      if (rafRef.current) cancelAnimationFrame(rafRef.current)
      wsRef.current?.close()
    }
  }, [connect])

  return { status, lastMessage }
}
