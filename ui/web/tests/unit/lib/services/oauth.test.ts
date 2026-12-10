import { HttpResponse, http } from 'msw'
import { setupServer } from 'msw/node'
import {
	afterAll,
	afterEach,
	beforeAll,
	describe,
	expect,
	it,
	vi
} from 'vitest'

// The api client pulls the auth store, which pulls SvelteKit navigation;
// none of that belongs in a node test.
vi.mock('#lib/auth', () => ({
	authStore: {
		handleSessionExpired: vi.fn()
	}
}))

import {
	oauthReturnNotice,
	prepareOAuth,
	startOAuth
} from '#lib/services/oauth'

const server = setupServer()

beforeAll(() => server.listen({ onUnhandledFrame: 'error' }))
afterEach(() => server.resetHandlers())
afterAll(() => server.close())

describe('oauth service', () => {
	it('posts a catalog target and returns the attempt', async () => {
		let body: unknown
		server.use(
			http.post('*/api/mcp/oauth/prepare', async ({ request }) => {
				body = await request.json()
				return HttpResponse.json({
					attemptId: 'a1',
					authorizeUrl: 'https://provider.example/authorize'
				})
			})
		)
		const res = await prepareOAuth({
			catalogName: 'io.demo/x',
			returnTo: '/plugins/catalog'
		})
		expect(body).toEqual({
			catalogName: 'io.demo/x',
			returnTo: '/plugins/catalog'
		})
		expect(res.attemptId).toBe('a1')
	})

	it('starts an attempt with the supplied client', async () => {
		let url = ''
		let body: unknown
		server.use(
			http.post('*/api/mcp/oauth/attempts/a1/start', async ({ request }) => {
				url = request.url
				body = await request.json()
				return HttpResponse.json({
					authorizeUrl: 'https://provider.example/authorize'
				})
			})
		)
		const res = await startOAuth('a1', {
			clientId: 'app-1',
			clientSecret: 's3cr3t'
		})
		expect(url).toContain('/api/mcp/oauth/attempts/a1/start')
		expect(body).toEqual({ clientId: 'app-1', clientSecret: 's3cr3t' })
		expect(res.authorizeUrl).toBe('https://provider.example/authorize')
	})
})

// The banner text is derived from the URL the backend redirected to:
// the reason is mapped to static text, never provider output.
describe('oauthReturnNotice', () => {
	const notice = (query: string, fallback = '') =>
		oauthReturnNotice(
			new URL(`http://ava.test/plugins/catalog${query}`),
			fallback
		)

	it('reads the success marker', () => {
		expect(notice('?oauth=connected')).toEqual({
			kind: 'success',
			message: 'Connected successfully'
		})
	})

	it('names the plugin and maps the reason', () => {
		expect(notice('?oauth_error=denied&oauth_name=GitHub%20MCP')).toEqual({
			kind: 'error',
			message: 'Connecting GitHub MCP failed: Sign-in was declined.'
		})
	})

	it('maps every allowlisted reason', () => {
		const text: Record<string, string> = {
			denied: 'Sign-in was declined.',
			expired: 'The sign-in attempt expired. Try again.',
			session_lost: 'Your ava session ended during sign-in. Start again.',
			issuer_mismatch:
				'The sign-in provider did not match the one this attempt started with.',
			exchange_failed: 'The sign-in could not be completed with the provider.',
			verify_failed:
				'The MCP connection could not be verified with the new sign-in.',
			conflict:
				'Another server already uses this tool prefix. Change the name.',
			target_changed: 'The server changed before sign-in completed. Try again.'
		}
		for (const [reason, message] of Object.entries(text)) {
			expect(notice(`?oauth_error=${reason}&oauth_name=X`)).toEqual({
				kind: 'error',
				message: `Connecting X failed: ${message}`
			})
		}
	})

	it('names no plugin when the page supplies none', () => {
		expect(notice('?oauth_error=denied')).toEqual({
			kind: 'error',
			message: 'Sign-in failed: Sign-in was declined.'
		})
	})

	it('does not repeat the generic prefix', () => {
		for (const reason of ['failed', 'unknown']) {
			expect(notice(`?oauth_error=${reason}`)).toEqual({
				kind: 'error',
				message: 'Sign-in failed.'
			})
		}
	})

	it('lets a failure win over a stale success marker', () => {
		expect(
			notice('?oauth=connected&oauth_error=denied&oauth_name=GitHub')
		).toEqual({
			kind: 'error',
			message: 'Connecting GitHub failed: Sign-in was declined.'
		})
	})

	it('treats an inherited property name as an unknown reason', () => {
		expect(notice('?oauth_error=constructor&oauth_name=X')).toEqual({
			kind: 'error',
			message: 'Connecting X failed: Sign-in failed.'
		})
	})

	it('falls back to the page name when the return carries none', () => {
		expect(notice('?oauth_error=verify_failed', 'Notes MCP')).toEqual({
			kind: 'error',
			message:
				'Connecting Notes MCP failed: The MCP connection could not be verified with the new sign-in.'
		})
	})

	it('maps an unknown reason to the generic text', () => {
		expect(notice('?oauth_error=weird&oauth_name=X')).toEqual({
			kind: 'error',
			message: 'Connecting X failed: Sign-in failed.'
		})
	})

	it('returns nothing without a marker', () => {
		expect(notice('')).toBeNull()
	})
})
