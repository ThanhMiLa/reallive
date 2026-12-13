import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createChatSocket } from '@/components/chat/chat-socket'
import type { ChatAck, ChatJoin, ChatMessage, ChatProblem } from '@/types/chat.types'

class MockWebSocket {
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3
  static instances: MockWebSocket[] = []

  readonly url: string
  readyState: number = MockWebSocket.CONNECTING
  sent: string[] = []
  closed = false
  onopen: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null

  constructor(url: string) {
    this.url = url
    MockWebSocket.instances.push(this)
  }

  send(data: string) {
    this.sent.push(data)
  }

  close() {
    this.closed = true
    this.readyState = MockWebSocket.CLOSED
  }

  open() {
    this.readyState = MockWebSocket.OPEN
    this.onopen?.(new Event('open'))
  }

  receive(data: unknown) {
    this.onmessage?.({ data } as MessageEvent)
  }

  triggerClose(code = 1000, reason = '') {
    this.readyState = MockWebSocket.CLOSED
    this.onclose?.({ code, reason } as CloseEvent)
  }
}

describe('createChatSocket', () => {
  beforeEach(() => {
    MockWebSocket.instances = []
    vi.stubGlobal('WebSocket', MockWebSocket)
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('derives ws and wss URLs safely from HTTP(S) origins', () => {
    createChatSocket('http://localhost:8888').connect()
    createChatSocket('https://live.example.com/').connect()
    createChatSocket('https://api.example.com/v1/', '/custom/ws').connect()

    expect(MockWebSocket.instances.map(instance => instance.url)).toEqual([
      'ws://localhost:8888/chat/ws',
      'wss://live.example.com/chat/ws',
      'wss://api.example.com/custom/ws',
    ])
  })

  it('emits connect on open, disconnect on close after open, and prevents duplicate active sockets', () => {
    const socket = createChatSocket('http://localhost:8888')
    const onConnect = vi.fn()
    const onDisconnect = vi.fn()
    const onConnectError = vi.fn()

    socket.on('connect', onConnect).on('disconnect', onDisconnect).on('connect_error', onConnectError)

    expect(socket.connected).toBe(false)
    socket.connect()
    socket.connect()
    expect(MockWebSocket.instances).toHaveLength(1)

    const ws = MockWebSocket.instances[0]
    ws.open()
    expect(socket.connected).toBe(true)
    expect(onConnect).toHaveBeenCalledTimes(1)

    socket.connect()
    expect(MockWebSocket.instances).toHaveLength(1)

    ws.triggerClose(1006, '')
    expect(socket.connected).toBe(false)
    expect(onDisconnect).toHaveBeenCalledTimes(1)
    expect(onDisconnect).toHaveBeenLastCalledWith('transport close')
    expect(onConnectError).not.toHaveBeenCalled()

    // Explicit client disconnect emits 'client disconnect' rather than 'transport close'.
    socket.connect()
    MockWebSocket.instances[1].open()
    socket.disconnect()
    expect(onDisconnect).toHaveBeenCalledTimes(2)
    expect(onDisconnect).toHaveBeenLastCalledWith('client disconnect')
  })

  it('emits connect_error when closed before open for both generic and custom ChatProblem close codes', () => {
    const socket = createChatSocket('http://localhost:8888')
    const onConnectError = vi.fn()
    const onDisconnect = vi.fn()
    socket.on('connect_error', onConnectError).on('disconnect', onDisconnect)

    socket.connect()
    MockWebSocket.instances[0].triggerClose(1006, '')

    expect(onDisconnect).not.toHaveBeenCalled()
    expect(onConnectError).toHaveBeenCalledTimes(1)
    const genericError = onConnectError.mock.calls[0][0] as Error & { data?: ChatProblem }
    expect(genericError).toBeInstanceOf(Error)
    expect(genericError.data).toBeUndefined()

    const problem: ChatProblem = {
      code: 'UNAUTHENTICATED',
      status: 401,
      message: 'Authentication required',
      retryable: false,
    }
    socket.connect()
    MockWebSocket.instances[1].triggerClose(4401, JSON.stringify(problem))

    expect(onConnectError).toHaveBeenCalledTimes(2)
    const problemError = onConnectError.mock.calls[1][0] as Error & { data?: ChatProblem }
    expect(problemError).toBeInstanceOf(Error)
    expect(problemError.data).toEqual(problem)

    socket.connect()
    MockWebSocket.instances[2].triggerClose(4403, 'not-json')
    expect(onConnectError).toHaveBeenCalledTimes(3)
    const invalidReasonError = onConnectError.mock.calls[2][0] as Error & { data?: ChatProblem }
    expect(invalidReasonError.data).toBeUndefined()
  })

  it('serializes chat:join and chat:send with incremental IDs and correlates ok and error ACKs', () => {
    const socket = createChatSocket('http://localhost:8888')
    socket.connect()
    const ws = MockWebSocket.instances[0]
    ws.open()

    const joinCallback = vi.fn<(error: Error | null, ack?: ChatAck<ChatJoin>) => void>()
    const sendCallback = vi.fn<(error: Error | null, ack?: ChatAck<ChatMessage>) => void>()

    socket.timeout(5000).emit('chat:join', { sessionId: 'stream-1' }, joinCallback)
    socket.timeout(5000).emit(
      'chat:send',
      { sessionId: 'stream-1', clientMessageId: 'client-1', content: 'Hello' },
      sendCallback,
    )

    expect(ws.sent.map(raw => JSON.parse(raw))).toEqual([
      { id: '1', event: 'chat:join', data: { sessionId: 'stream-1' } },
      { id: '2', event: 'chat:send', data: { sessionId: 'stream-1', clientMessageId: 'client-1', content: 'Hello' } },
    ])

    const joinData: ChatJoin = { sessionId: 'stream-1', canRead: true, canSend: true, watermark: 'cursor-1' }
    ws.receive(JSON.stringify({ id: '1', ack: true, ok: true, data: joinData }))
    expect(joinCallback).toHaveBeenCalledWith(null, { ok: true, data: joinData })

    const bannedProblem: ChatProblem = {
      code: 'CHAT_BANNED',
      status: 403,
      message: 'You are banned from sending messages.',
      retryable: false,
    }
    ws.receive(JSON.stringify({ id: '2', ack: true, ok: false, error: bannedProblem }))
    expect(sendCallback).toHaveBeenCalledWith(null, { ok: false, error: bannedProblem })
  })

  it('sends fire-and-forget chat:leave without an id field', () => {
    const socket = createChatSocket('http://localhost:8888')
    socket.emit('chat:leave', { sessionId: 'stream-1' })

    socket.connect()
    const ws = MockWebSocket.instances[0]
    ws.open()

    socket.emit('chat:leave', { sessionId: 'stream-1' })
    expect(ws.sent).toHaveLength(1)
    const parsed = JSON.parse(ws.sent[0]) as Record<string, unknown>
    expect(parsed).toEqual({ event: 'chat:leave', data: { sessionId: 'stream-1' } })
    expect('id' in parsed).toBe(false)
  })

  it('fails ACK callbacks asynchronously when emitting while disconnected', async () => {
    const socket = createChatSocket('http://localhost:8888')
    const callback = vi.fn()

    socket.timeout(5000).emit('chat:join', { sessionId: 'stream-1' }, callback)
    expect(callback).not.toHaveBeenCalled()

    await Promise.resolve()
    expect(callback).toHaveBeenCalledTimes(1)
    expect(callback.mock.calls[0][0]).toBeInstanceOf(Error)
    expect((callback.mock.calls[0][0] as Error).message).toBe('WebSocket is not connected')
  })

  it('rejects pending ACK callbacks on timeout expiration and ignores late ACKs', () => {
    vi.useFakeTimers()
    const socket = createChatSocket('http://localhost:8888')
    socket.connect()
    const ws = MockWebSocket.instances[0]
    ws.open()

    const callback = vi.fn()
    socket.timeout(5000).emit('chat:join', { sessionId: 'stream-1' }, callback)

    vi.advanceTimersByTime(4999)
    expect(callback).not.toHaveBeenCalled()

    vi.advanceTimersByTime(1)
    expect(callback).toHaveBeenCalledTimes(1)
    expect(callback.mock.calls[0][0]).toBeInstanceOf(Error)
    expect((callback.mock.calls[0][0] as Error).message).toBe('operation has timed out')

    ws.receive(JSON.stringify({ id: '1', ack: true, ok: true, data: { sessionId: 'stream-1' } }))
    expect(callback).toHaveBeenCalledTimes(1)
  })

  it('rejects pending ACKs immediately when the socket closes or disconnects', () => {
    vi.useFakeTimers()
    const socket = createChatSocket('http://localhost:8888')
    socket.connect()
    const ws1 = MockWebSocket.instances[0]
    ws1.open()

    const pendingOnClose = vi.fn()
    socket.timeout(5000).emit('chat:join', { sessionId: 'stream-1' }, pendingOnClose)
    ws1.triggerClose(1006, '')

    expect(pendingOnClose).toHaveBeenCalledTimes(1)
    expect((pendingOnClose.mock.calls[0][0] as Error).message).toBe('WebSocket disconnected')

    vi.advanceTimersByTime(10000)
    expect(pendingOnClose).toHaveBeenCalledTimes(1)

    socket.connect()
    const ws2 = MockWebSocket.instances[1]
    ws2.open()
    const pendingOnDisconnect = vi.fn()
    const onDisconnect = vi.fn()
    socket.on('disconnect', onDisconnect)
    socket.timeout(5000).emit('chat:send', { sessionId: 'stream-1', clientMessageId: 'c1', content: 'hi' }, pendingOnDisconnect)

    socket.disconnect()
    expect(ws2.closed).toBe(true)
    expect(socket.connected).toBe(false)
    expect(pendingOnDisconnect).toHaveBeenCalledTimes(1)
    expect((pendingOnDisconnect.mock.calls[0][0] as Error).message).toBe('WebSocket disconnected')
    expect(onDisconnect).toHaveBeenCalledTimes(1)
  })

  it('dispatches server push events for chat:message and chat:closed', () => {
    const socket = createChatSocket('http://localhost:8888')
    const onMessage = vi.fn()
    const onClosed = vi.fn()
    socket.on('chat:message', onMessage).on('chat:closed', onClosed)

    socket.connect()
    const ws = MockWebSocket.instances[0]
    ws.open()

    const message: ChatMessage = {
      id: '00000000-0000-4000-8000-000000000001',
      cursor: 'cursor-1',
      streamId: 'stream-1',
      channelId: 'channel-1',
      userId: 'user-1',
      clientMessageId: 'client-1',
      sequence: 1,
      content: 'Hello world',
      sender: { displayName: 'Alice', avatarUrl: null },
      createdAt: '2026-12-12T18:45:44Z',
    }
    const closedProblem: ChatProblem = {
      code: 'CHAT_CLOSED',
      status: 409,
      message: 'Chat is not open',
      retryable: false,
    }

    ws.receive(JSON.stringify({ event: 'chat:message', data: message }))
    ws.receive(JSON.stringify({ event: 'chat:closed', data: closedProblem }))

    expect(onMessage).toHaveBeenCalledWith(message)
    expect(onClosed).toHaveBeenCalledWith(closedProblem)
  })

  it('ignores malformed inbound frames safely without throwing', () => {
    const socket = createChatSocket('http://localhost:8888')
    const onMessage = vi.fn()
    socket.on('chat:message', onMessage)

    socket.connect()
    const ws = MockWebSocket.instances[0]
    ws.open()

    expect(() => {
      ws.receive('{invalid json')
      ws.receive('null')
      ws.receive('"string-frame"')
      ws.receive(new ArrayBuffer(8))
      ws.receive(JSON.stringify({ ack: true, id: 'unknown', ok: true }))
    }).not.toThrow()

    expect(onMessage).not.toHaveBeenCalled()
  })

  it('prevents stale WebSocket instances from corrupting a newer connection and supports removeAllListeners', () => {
    const socket = createChatSocket('http://localhost:8888')
    const onConnect = vi.fn()
    const onDisconnect = vi.fn()
    const onConnectError = vi.fn()
    const onMessage = vi.fn()

    socket
      .on('connect', onConnect)
      .on('disconnect', onDisconnect)
      .on('connect_error', onConnectError)
      .on('chat:message', onMessage)

    socket.connect()
    const staleWs = MockWebSocket.instances[0]
    const staleOnOpen = staleWs.onopen
    const staleOnMessage = staleWs.onmessage
    const staleOnClose = staleWs.onclose

    socket.disconnect()
    expect(onDisconnect).not.toHaveBeenCalled()

    socket.connect()
    const activeWs = MockWebSocket.instances[1]
    activeWs.open()
    expect(onConnect).toHaveBeenCalledTimes(1)
    expect(socket.connected).toBe(true)

    // Invoke retained handlers from the stale socket to ensure state is untouched.
    staleOnOpen?.(new Event('open'))
    staleOnMessage?.({ data: JSON.stringify({ event: 'chat:message', data: { content: 'stale' } }) } as MessageEvent)
    staleOnClose?.({ code: 1006, reason: '' } as CloseEvent)

    expect(socket.connected).toBe(true)
    expect(onConnect).toHaveBeenCalledTimes(1)
    expect(onDisconnect).not.toHaveBeenCalled()
    expect(onConnectError).not.toHaveBeenCalled()
    expect(onMessage).not.toHaveBeenCalled()

    socket.removeAllListeners()
    activeWs.receive(JSON.stringify({ event: 'chat:message', data: { content: 'after-remove' } }))
    activeWs.triggerClose(1000, '')
    expect(onMessage).not.toHaveBeenCalled()
    expect(onDisconnect).not.toHaveBeenCalled()
  })
})
