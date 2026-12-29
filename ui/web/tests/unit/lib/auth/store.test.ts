import { HttpResponse, http } from 'msw'
import { setupServer } from 'msw/node'
import {
	afterAll,
	afterEach,
	beforeAll,
	describe,
	expect,
	it,
	onTestFinished,
	vi
} from 'vitest'
import { AuthStore } from '#lib/auth/store.svelte'

const server = setupServer(
	// Node fetch has no cookie jar; "has session" here just means the server
	// says so. Cookie mechanics are the browser's job (browser-verified).
	http.get('*/api/auth/me', () => new HttpResponse(null, { status: 200 })),
	http.post('*/api/auth/exchange', async ({ request }) => {
		const { token } = (await request.json()) as { token: string }
		if (token !== 'secret-token') {
			return HttpResponse.json({ message: 'Invalid token' }, { status: 401 })
		}
		return new HttpResponse(null, {
			status: 200,
			headers: {
				'Set-Cookie': 'ava_session=s; Path=/; HttpOnly; SameSite=Strict'
			}
		})
	}),
	http.post(
		'*/api/auth/logout',
		() =>
			new HttpResponse(null, {
				status: 204,
				headers: { 'Set-Cookie': 'ava_session=; Max-Age=0' }
			})
	)
)

beforeAll(() => server.listen({ onUnhandledFrame: 'error' }))
afterEach(() => server.resetHandlers())
afterAll(() => server.close())

describe('AuthStore (token session provider)', () => {
	it('restores an authenticated session from GET /auth/me', async () => {
		const store = new AuthStore()
		await store.initialize()
		expect(store.isAuthenticated).toBe(true)
	})

	it('starts unauthenticated when /auth/me rejects with 401', async () => {
		const store = new AuthStore()
		server.use(
			http.get('*/api/auth/me', () =>
				HttpResponse.json({ message: 'No session' }, { status: 401 })
			)
		)
		await store.initialize()
		expect(store.isAuthenticated).toBe(false)
	})

	it('authenticates via submitToken and POST /auth/exchange', async () => {
		const store = new AuthStore()
		await store.submitToken('secret-token')
		expect(store.isAuthenticated).toBe(true)
	})

	it('rejects an invalid token with the server message and stays unauthenticated', async () => {
		const store = new AuthStore()
		await expect(store.submitToken('wrong')).rejects.toThrow('Invalid token')
		expect(store.isAuthenticated).toBe(false)
	})

	it('logs out via POST /auth/logout and clears state', async () => {
		const store = new AuthStore()
		await store.submitToken('secret-token')
		await store.logout()
		expect(store.isAuthenticated).toBe(false)
	})

	it('clears state without network on handleSessionExpired', async () => {
		const store = new AuthStore()
		await store.submitToken('secret-token')
		store.handleSessionExpired()
		expect(store.isAuthenticated).toBe(false)
	})

	it('clears an existing session when the probe returns an empty 204', async () => {
		const store = new AuthStore()
		await store.initialize()
		expect(store.isAuthenticated).toBe(true)
		server.use(
			http.get('*/api/auth/me', () => new HttpResponse(null, { status: 204 }))
		)
		await store.initialize()
		expect(store.isAuthenticated).toBe(false)
	})

	it('stays unauthenticated when /auth/me answers 200 with a non-empty body', async () => {
		const store = new AuthStore()
		server.use(
			http.get('*/api/auth/me', () =>
				HttpResponse.json({ message: 'Not the session probe' }, { status: 200 })
			)
		)
		await store.initialize()
		expect(store.isAuthenticated).toBe(false)
	})

	it('stays unauthenticated when the server is unreachable', async () => {
		const store = new AuthStore()
		server.use(http.get('*/api/auth/me', () => HttpResponse.error()))
		await store.initialize()
		expect(store.isAuthenticated).toBe(false)
	})

	it('rejects submitToken when /auth/exchange answers 200 with the bundled HTML fallback', async () => {
		const store = new AuthStore()
		server.use(
			http.post('*/api/auth/exchange', () =>
				HttpResponse.html('<!doctype html><html><body>app</body></html>', {
					status: 200
				})
			)
		)
		await expect(store.submitToken('secret-token')).rejects.toThrow(
			'Unexpected response from the server'
		)
		expect(store.isAuthenticated).toBe(false)
	})

	it.each([
		{
			name: 'session probe',
			signIn: true,
			send: (store: AuthStore) => store.initialize(),
			outcome: 'fulfilled'
		},
		{
			name: 'token exchange',
			signIn: false,
			send: (store: AuthStore) => store.submitToken('secret-token'),
			outcome: 'rejected'
		}
	])(
		'$name settles when the auth body stalls',
		async ({ signIn, send, outcome: expectedOutcome }) => {
			const store = new AuthStore()
			if (signIn) {
				await store.initialize()
				expect(store.isAuthenticated).toBe(true)
			}
			const { promise: pulled, resolve: markPulled } =
				Promise.withResolvers<void>()
			let releaseBody: (() => void) | undefined
			const fetchSpy = vi
				.spyOn(globalThis, 'fetch')
				.mockImplementationOnce(async (input, init) => {
					const { signal } =
						input instanceof Request ? input : new Request(input, init)
					const stream = new ReadableStream<Uint8Array>(
						{
							start(controller) {
								const abort = () => controller.error(signal.reason)
								releaseBody = () => {
									signal.removeEventListener('abort', abort)
									controller.error()
								}
								if (signal.aborted) {
									abort()
								} else {
									signal.addEventListener('abort', abort, { once: true })
								}
							},
							pull() {
								markPulled()
							}
						},
						{ highWaterMark: 0 }
					)
					return new Response(stream, { status: 200 })
				})
			onTestFinished(() => {
				fetchSpy.mockRestore()
				vi.useRealTimers()
				releaseBody?.()
			})
			vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
			let outcome: 'pending' | 'fulfilled' | 'rejected' = 'pending'
			void send(store).then(
				() => {
					outcome = 'fulfilled'
				},
				() => {
					outcome = 'rejected'
				}
			)
			await pulled
			await vi.advanceTimersByTimeAsync(29_999)
			expect(outcome).toBe('pending')
			await vi.advanceTimersByTimeAsync(1)
			expect(outcome).toBe(expectedOutcome)
			expect(store.isAuthenticated).toBe(false)
		}
	)
})
