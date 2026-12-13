import type { ChatAck, ChatProblem } from '@/types/chat.types'

export type ChatAckCallback<T = unknown> = (error: Error | null, ack?: ChatAck<T>) => void

export interface ChatSocketEmitter {
  emit<T = unknown>(event: string, data?: unknown, callback?: ChatAckCallback<T>): ChatSocket
}

export interface ChatSocket {
  readonly connected: boolean
  on<Args extends unknown[] = unknown[]>(event: string, handler: (...args: Args) => void): ChatSocket
  connect(): ChatSocket
  disconnect(): ChatSocket
  removeAllListeners(): ChatSocket
  timeout(ms: number): ChatSocketEmitter
  emit<T = unknown>(event: string, data?: unknown, callback?: ChatAckCallback<T>): ChatSocket
}

type EventHandler = (...args: unknown[]) => void

interface PendingAck {
  timer?: ReturnType<typeof setTimeout>
  callback: ChatAckCallback<unknown>
}

const RESERVED_EVENTS = new Set(['connect', 'disconnect', 'connect_error'])

function toWebSocketUrl(origin: string, path: string): string {
  const url = new URL(path, origin)
  if (url.protocol === 'http:') {
    url.protocol = 'ws:'
  } else if (url.protocol === 'https:') {
    url.protocol = 'wss:'
  }
  return url.toString()
}

function isChatProblem(value: unknown): value is ChatProblem {
  if (typeof value !== 'object' || value === null) return false
  const candidate = value as Record<string, unknown>
  return (
    typeof candidate.code === 'string' &&
    typeof candidate.status === 'number' &&
    typeof candidate.message === 'string' &&
    typeof candidate.retryable === 'boolean'
  )
}

function getReadyStateConstants() {
  return {
    CONNECTING: typeof WebSocket !== 'undefined' && typeof WebSocket.CONNECTING === 'number' ? WebSocket.CONNECTING : 0,
    OPEN: typeof WebSocket !== 'undefined' && typeof WebSocket.OPEN === 'number' ? WebSocket.OPEN : 1,
  }
}

export function createChatSocket(origin: string, path = '/chat/ws'): ChatSocket {
  const url = toWebSocketUrl(origin, path)
  const listeners = new Map<string, EventHandler[]>()
  const pendingAcks = new Map<string, PendingAck>()
  let ws: WebSocket | null = null
  let opened = false
  let nextAckId = 0

  function emitLocal(event: string, ...args: unknown[]) {
    const handlers = listeners.get(event)
    if (!handlers?.length) return
    for (const handler of [...handlers]) {
      handler(...args)
    }
  }

  function rejectPendingAcks(error: Error) {
    if (pendingAcks.size === 0) return
    const pending = [...pendingAcks.values()]
    pendingAcks.clear()
    for (const entry of pending) {
      if (entry.timer !== undefined) clearTimeout(entry.timer)
      entry.callback(error)
    }
  }

  function detachHandlers(target: WebSocket) {
    target.onopen = null
    target.onmessage = null
    target.onerror = null
    target.onclose = null
  }

  function sendEvent<T = unknown>(
    event: string,
    data?: unknown,
    callback?: ChatAckCallback<T>,
    timeoutMs?: number,
  ): ChatSocket {
    const { OPEN } = getReadyStateConstants()
    if (!ws || ws.readyState !== OPEN) {
      if (callback) {
        queueMicrotask(() => callback(new Error('WebSocket is not connected')))
      }
      return socket
    }

    const frame: Record<string, unknown> = {}
    let ackId: string | undefined
    if (callback) {
      ackId = String(++nextAckId)
      frame.id = ackId
      const entry: PendingAck = {
        callback: callback as ChatAckCallback<unknown>,
      }
      if (timeoutMs !== undefined) {
        const currentAckId = ackId
        entry.timer = setTimeout(() => {
          if (!pendingAcks.delete(currentAckId)) return
          callback(new Error('operation has timed out'))
        }, timeoutMs)
      }
      pendingAcks.set(ackId, entry)
    }
    frame.event = event
    if (data !== undefined) {
      frame.data = data
    }

    try {
      ws.send(JSON.stringify(frame))
    } catch (error) {
      if (ackId !== undefined) {
        const entry = pendingAcks.get(ackId)
        if (entry) {
          pendingAcks.delete(ackId)
          if (entry.timer !== undefined) clearTimeout(entry.timer)
        }
        if (callback) {
          const failure = error instanceof Error ? error : new Error('WebSocket send failed')
          queueMicrotask(() => callback(failure))
        }
      }
    }
    return socket
  }

  const socket: ChatSocket = {
    get connected() {
      const { OPEN } = getReadyStateConstants()
      return ws !== null && ws.readyState === OPEN
    },

    on<Args extends unknown[] = unknown[]>(event: string, handler: (...args: Args) => void) {
      const existing = listeners.get(event) ?? []
      listeners.set(event, [...existing, handler as EventHandler])
      return socket
    },

    connect() {
      const { CONNECTING, OPEN } = getReadyStateConstants()
      if (ws && (ws.readyState === CONNECTING || ws.readyState === OPEN)) {
        return socket
      }
      if (ws) {
        detachHandlers(ws)
      }
      const current = new WebSocket(url)
      ws = current
      opened = false

      current.onopen = () => {
        if (ws !== current) return
        opened = true
        emitLocal('connect')
      }

      current.onmessage = (event: MessageEvent) => {
        if (ws !== current || typeof event.data !== 'string') return
        let parsed: unknown
        try {
          parsed = JSON.parse(event.data)
        } catch {
          return
        }
        if (typeof parsed !== 'object' || parsed === null) return
        const frame = parsed as Record<string, unknown>

        if (frame.ack === true && typeof frame.id === 'string') {
          const entry = pendingAcks.get(frame.id)
          if (!entry) return
          pendingAcks.delete(frame.id)
          if (entry.timer !== undefined) clearTimeout(entry.timer)
          const ack: ChatAck<unknown> = frame.ok === true
            ? { ok: true, data: frame.data }
            : { ok: false, error: frame.error as ChatProblem }
          entry.callback(null, ack)
          return
        }

        if (typeof frame.event === 'string' && !RESERVED_EVENTS.has(frame.event)) {
          if ('data' in frame) {
            emitLocal(frame.event, frame.data)
          } else {
            emitLocal(frame.event)
          }
        }
      }

      current.onerror = () => undefined

      current.onclose = (event: CloseEvent) => {
        if (ws !== current) return
        detachHandlers(current)
        ws = null
        const wasOpened = opened
        opened = false
        rejectPendingAcks(new Error('WebSocket disconnected'))

        if (!wasOpened) {
          const error = new Error('WebSocket connection failed') as Error & { data?: ChatProblem }
          if (event.code >= 4000 && event.code <= 4999 && event.reason) {
            try {
              const reason: unknown = JSON.parse(event.reason)
              if (isChatProblem(reason)) {
                error.data = reason
              }
            } catch {
              // Ignore non-JSON close reasons and fall back to generic connect_error.
            }
          }
          emitLocal('connect_error', error)
          return
        }

        emitLocal('disconnect', 'transport close')
      }

      return socket
    },

    disconnect() {
      const current = ws
      const wasOpened = opened
      ws = null
      opened = false
      if (current) {
        detachHandlers(current)
        try {
          current.close()
        } catch {
          // Ignore close errors when socket is already closing or closed.
        }
      }
      rejectPendingAcks(new Error('WebSocket disconnected'))
      if (wasOpened) {
        emitLocal('disconnect', 'client disconnect')
      }
      return socket
    },

    removeAllListeners() {
      listeners.clear()
      return socket
    },

    timeout(ms: number) {
      return {
        emit<T = unknown>(event: string, data?: unknown, callback?: ChatAckCallback<T>) {
          return sendEvent(event, data, callback, ms)
        },
      }
    },

    emit<T = unknown>(event: string, data?: unknown, callback?: ChatAckCallback<T>) {
      return sendEvent(event, data, callback)
    },
  }

  return socket
}
