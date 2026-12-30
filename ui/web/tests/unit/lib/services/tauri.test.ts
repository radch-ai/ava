import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

type FakeChannel = {
	onmessage: ((value: unknown) => void) | null
}

const mocks = vi.hoisted(() => ({
	invoke: vi.fn(),
	channels: [] as FakeChannel[]
}))

vi.mock('@tauri-apps/api/core', () => ({
	invoke: mocks.invoke,
	Channel: class {
		onmessage: ((value: unknown) => void) | null = null
		constructor() {
			mocks.channels.push(this)
		}
	}
}))

import { openNativeSocket } from '#lib/services/tauri'

beforeEach(() => {
	vi.clearAllMocks()
	mocks.channels.length = 0
})

afterEach(() => {
	vi.useRealTimers()
})

describe('openNativeSocket', () => {
	it('closes only after registration resolves and ignores late events', async () => {
		const registration = Promise.withResolvers<void>()
		mocks.invoke.mockReturnValueOnce(registration.promise)
		const onMessage = vi.fn()
		const onClose = vi.fn()
		const transport = openNativeSocket(onMessage, onClose)

		expect(mocks.invoke).toHaveBeenCalledTimes(1)
		expect(mocks.invoke.mock.calls[0][0]).toBe('socket_open')
		expect(mocks.invoke.mock.calls[0][1].socketId).toBeTypeOf('string')
		expect(mocks.invoke.mock.calls[0][1].events).toBe(mocks.channels[0])

		transport.close()
		expect(mocks.invoke).toHaveBeenCalledTimes(1)
		registration.resolve()
		await vi.waitFor(() => expect(mocks.invoke).toHaveBeenCalledTimes(2))
		expect(mocks.invoke.mock.calls[1][0]).toBe('socket_close')
		expect(mocks.invoke.mock.calls[1][1].socketId).toBe(
			mocks.invoke.mock.calls[0][1].socketId
		)

		mocks.channels[0].onmessage?.({ type: 'open' })
		mocks.channels[0].onmessage?.({ type: 'text', text: 'late' })
		mocks.channels[0].onmessage?.({ type: 'close', reason: 'lost' })
		expect(onMessage).not.toHaveBeenCalled()
		expect(onClose).not.toHaveBeenCalled()
		expect(transport.open).toBe(false)
	})

	it('sends queued text in call order after opening', async () => {
		mocks.invoke.mockResolvedValue(undefined)
		const transport = openNativeSocket(vi.fn(), vi.fn())
		mocks.channels[0].onmessage?.({ type: 'open' })
		expect(transport.open).toBe(true)

		transport.send('first')
		transport.send('second')
		await vi.waitFor(() => expect(mocks.invoke).toHaveBeenCalledTimes(3))
		expect(
			mocks.invoke.mock.calls.slice(1).map((call) => call[1].text)
		).toEqual(['first', 'second'])
	})

	it('reports terminal close reasons once and maps missing auth to unauthorized', async () => {
		mocks.invoke.mockResolvedValueOnce(undefined)
		const onClose = vi.fn()
		const transport = openNativeSocket(vi.fn(), onClose)
		mocks.channels[0].onmessage?.({ type: 'open' })
		mocks.channels[0].onmessage?.({ type: 'close', reason: 'unauthorized' })
		mocks.channels[0].onmessage?.({ type: 'close', reason: 'lost' })
		expect(onClose).toHaveBeenCalledTimes(1)
		expect(onClose).toHaveBeenCalledWith('unauthorized')
		expect(transport.open).toBe(false)

		mocks.invoke.mockRejectedValueOnce({
			code: 'not_authenticated',
			message: 'Sign in to a server first.'
		})
		const rejected = vi.fn()
		openNativeSocket(vi.fn(), rejected)
		await vi.waitFor(() =>
			expect(rejected).toHaveBeenCalledWith('unauthorized')
		)
	})
})
