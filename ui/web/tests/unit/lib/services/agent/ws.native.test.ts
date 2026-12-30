import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

type FakeSocket = {
	open: boolean
	closed: boolean
	sent: string[]
	onMessage: (data: string) => void
	onClose: (reason: string) => void
	closeCalls: number
}

const mocks = vi.hoisted(() => ({
	sockets: [] as FakeSocket[],
	handleSessionExpired: vi.fn()
}))

vi.mock('#lib/auth', () => ({
	authStore: { handleSessionExpired: mocks.handleSessionExpired }
}))

vi.mock('#lib/services/tauri', () => ({
	nativeTransport: true,
	openNativeSocket: vi.fn(
		(onMessage: (text: string) => void, onClose: (reason: string) => void) => {
			const socket: FakeSocket = {
				open: false,
				closed: false,
				sent: [],
				onMessage,
				onClose,
				closeCalls: 0
			}
			mocks.sockets.push(socket)
			return {
				get open() {
					return socket.open && !socket.closed
				},
				send(text: string) {
					socket.sent.push(text)
				},
				close() {
					socket.closed = true
					socket.open = false
					socket.closeCalls += 1
				}
			}
		}
	)
}))

import {
	type AgentSocketEvent,
	type AgentSocketState,
	createAgentSocket
} from '#lib/services/agent/ws'

const idleLane = {
	active: false,
	working: false,
	compacting: false,
	reasoning: false,
	model: ''
}

function frame(socket: FakeSocket, value: unknown) {
	socket.onMessage(JSON.stringify(value))
}

function ready(socket: FakeSocket) {
	frame(socket, {
		type: 'sync_ready',
		data: {
			cursor: 'v1:h1:9',
			queue: { items: [], held: false },
			lane: idleLane
		}
	})
}

beforeEach(() => {
	vi.clearAllMocks()
	mocks.sockets.length = 0
})

afterEach(() => {
	vi.useRealTimers()
})

describe('agent socket (native transport)', () => {
	it('runs the sync handshake and ignores frames after terminal invalidation', async () => {
		vi.useFakeTimers()
		const events: AgentSocketEvent[] = []
		const states: AgentSocketState[] = []
		createAgentSocket(
			'_superagent',
			(event) => events.push(event),
			(state) => states.push(state)
		)

		expect(mocks.sockets).toHaveLength(1)
		const socket = mocks.sockets[0]
		socket.open = true
		frame(socket, { type: 'connected', data: { conn_id: 'c1' } })
		expect(states).toContain('syncing')
		const sync = JSON.parse(socket.sent[0]) as {
			type: string
			agent_id: string
		}
		expect(sync).toMatchObject({ type: 'sync', agent_id: '_superagent' })

		ready(socket)
		expect(states).toContain('live')
		frame(socket, {
			type: 'message_chunk',
			data: { id: 'chunk-1', delta: 'hi', seq: 1 }
		})
		expect(events).toContainEqual({
			type: 'message_chunk',
			data: { id: 'chunk-1', delta: 'hi', seq: 1 }
		})

		const eventCount = events.length
		socket.open = false
		socket.onClose('invalidated')
		await vi.advanceTimersByTimeAsync(20_000)
		expect(mocks.sockets).toHaveLength(1)
		frame(socket, {
			type: 'message_chunk',
			data: { id: 'chunk-1', delta: 'late', seq: 2 }
		})
		expect(events).toHaveLength(eventCount)
	})

	it('reconnects on loss and stops after unauthorized', async () => {
		vi.useFakeTimers()
		createAgentSocket('_superagent', vi.fn(), vi.fn())
		const first = mocks.sockets[0]
		first.open = true
		first.open = false
		first.onClose('lost')
		await vi.advanceTimersByTimeAsync(2_000)
		expect(mocks.sockets).toHaveLength(2)

		const second = mocks.sockets[1]
		second.open = true
		second.open = false
		second.onClose('unauthorized')
		expect(mocks.handleSessionExpired).toHaveBeenCalledTimes(1)
		await vi.advanceTimersByTimeAsync(20_000)
		expect(mocks.sockets).toHaveLength(2)
	})
})
