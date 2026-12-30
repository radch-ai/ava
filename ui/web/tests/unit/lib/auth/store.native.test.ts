import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'

const core = vi.hoisted(() => ({
	invoke: vi.fn()
}))

vi.mock('$app/navigation', () => ({ goto: vi.fn() }))
vi.mock('$app/paths', () => ({ resolve: (path: string) => path }))
vi.mock('@tauri-apps/api/core', () => ({
	invoke: core.invoke,
	Channel: class FakeChannel {
		onmessage = null
	}
}))
vi.mock('#lib/services/tauri', async (importOriginal) => {
	const actual = await importOriginal<typeof import('#lib/services/tauri')>()
	return { ...actual, nativeTransport: true }
})

import { AuthStore } from '#lib/auth/store.svelte'

beforeEach(() => {
	vi.clearAllMocks()
})

describe('AuthStore (native transport)', () => {
	it('restores a session through the native auth probe', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 200,
			contentType: null,
			body: ''
		})
		const store = new AuthStore()
		await store.initialize()
		expect(store.isAuthenticated).toBe(true)
		expect(core.invoke).toHaveBeenCalledWith('api_request', {
			request: expect.objectContaining({
				method: 'GET',
				target: '/api/auth/me'
			})
		})
	})

	it('rejects an HTML or 204 probe', async () => {
		for (const response of [
			{
				status: 200,
				contentType: 'text/html',
				body: '<!doctype html><html><body>app</body></html>'
			},
			{ status: 204, contentType: null, body: null }
		]) {
			core.invoke.mockResolvedValueOnce(response)
			const store = new AuthStore()
			await store.initialize()
			expect(store.isAuthenticated).toBe(false)
		}
	})

	it('exchanges a token through the native bridge', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 200,
			contentType: null,
			body: ''
		})
		const store = new AuthStore()
		await store.submitToken('secret-token')
		expect(store.isAuthenticated).toBe(true)
		expect(core.invoke).toHaveBeenCalledWith('api_request', {
			request: expect.objectContaining({
				method: 'POST',
				target: '/api/auth/exchange',
				contentType: 'application/json',
				body: JSON.stringify({ token: 'secret-token' })
			})
		})
	})

	it('rejects an HTML exchange response', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 200,
			contentType: 'text/html',
			body: '<!doctype html><html><body>app</body></html>'
		})
		const store = new AuthStore()
		await expect(store.submitToken('secret-token')).rejects.toThrow(
			'Unexpected response from the server'
		)
		expect(store.isAuthenticated).toBe(false)
	})

	it('rejects an invalid token with the server message', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 401,
			contentType: 'application/json',
			body: JSON.stringify({ message: 'Invalid token' })
		})
		const store = new AuthStore()
		await expect(store.submitToken('wrong')).rejects.toThrow('Invalid token')
		expect(store.isAuthenticated).toBe(false)
	})

	it('clears local state when native logout cannot reach the server', async () => {
		core.invoke.mockResolvedValueOnce({
			status: 200,
			contentType: null,
			body: ''
		})
		const store = new AuthStore()
		await store.submitToken('secret-token')
		expect(store.isAuthenticated).toBe(true)
		core.invoke.mockRejectedValueOnce({
			code: 'network_error',
			message: 'Server is unreachable.'
		})
		await store.logout()
		expect(store.isAuthenticated).toBe(false)
	})
	it('stays signed out when the exchange server is unreachable', async () => {
		core.invoke.mockRejectedValueOnce({
			code: 'network_error',
			message: 'Server is unreachable.'
		})
		const store = new AuthStore()
		await expect(store.submitToken('secret-token')).rejects.toThrow(
			'Server is unreachable.'
		)
		expect(store.isAuthenticated).toBe(false)
	})

	it('ignores the browser deadline once the native answer arrives', async () => {
		vi.useFakeTimers()
		onTestFinished(() => {
			vi.useRealTimers()
		})
		const answer = Promise.withResolvers<{
			status: number
			contentType: null
			body: string
		}>()
		core.invoke.mockReturnValueOnce(answer.promise)
		const store = new AuthStore()
		const ready = store.initialize()
		await vi.advanceTimersByTimeAsync(30_000)
		answer.resolve({ status: 200, contentType: null, body: '' })
		await ready
		expect(store.isAuthenticated).toBe(true)
	})
})
