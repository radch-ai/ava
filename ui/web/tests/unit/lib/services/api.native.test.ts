import { beforeEach, describe, expect, it, vi } from 'vitest'

const core = vi.hoisted(() => ({
	invoke: vi.fn()
}))
const auth = vi.hoisted(() => ({
	handleSessionExpired: vi.fn()
}))

vi.mock('@tauri-apps/api/core', () => ({
	invoke: core.invoke,
	Channel: class FakeChannel {
		onmessage = null
	}
}))

vi.mock('#lib/auth', () => ({
	authStore: {
		handleSessionExpired: auth.handleSessionExpired
	}
}))

vi.mock('#lib/services/tauri', async (importOriginal) => {
	const actual = await importOriginal<typeof import('#lib/services/tauri')>()
	return { ...actual, nativeTransport: true }
})

import { api } from '#lib/services/api'

beforeEach(() => {
	vi.clearAllMocks()
})

describe('api (native transport)', () => {
	it('routes JSON patches through the native bridge and decodes the response', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 200,
			contentType: 'application/json',
			body: JSON.stringify({ name: 'One' })
		})

		await expect(
			api.patch('agent/a', { json: { name: 'One' } }).json()
		).resolves.toEqual({ name: 'One' })

		expect(core.invoke).toHaveBeenCalledTimes(1)
		expect(core.invoke).toHaveBeenCalledWith('api_request', {
			request: expect.objectContaining({
				method: 'PATCH',
				target: '/api/agent/a',
				contentType: 'application/json',
				body: '{"name":"One"}'
			})
		})
	})

	it('preserves encoded queries and bodyless 204 responses', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 200,
			contentType: 'application/json',
			body: '{}'
		})
		await api.get('agent/a?cursor=one%20two').json()
		expect(core.invoke).toHaveBeenLastCalledWith('api_request', {
			request: expect.objectContaining({
				method: 'GET',
				target: '/api/agent/a?cursor=one%20two'
			})
		})

		core.invoke.mockResolvedValueOnce({
			status: 204,
			contentType: null,
			body: null
		})
		const response = await api.delete('agent/a')
		expect(response.status).toBe(204)
		await expect(response.text()).resolves.toBe('')
	})

	it('surfaces the server message and signals auth on 401', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 401,
			contentType: 'application/json',
			body: JSON.stringify({ message: 'Session expired' })
		})

		await expect(api.get('agent/a').json()).rejects.toThrow('Session expired')
		expect(auth.handleSessionExpired).toHaveBeenCalledTimes(1)
		expect(core.invoke).toHaveBeenCalledTimes(1)
	})

	it('turns typed IPC failures into errors without falling back to browser fetch', async () => {
		const fetchSpy = vi.spyOn(globalThis, 'fetch')
		core.invoke.mockRejectedValueOnce({
			code: 'network_error',
			message: 'Server is unreachable.'
		})

		await expect(api.get('agent/a').json()).rejects.toThrow(
			'Server is unreachable.'
		)
		expect(fetchSpy).not.toHaveBeenCalled()
		fetchSpy.mockRestore()
	})
})
