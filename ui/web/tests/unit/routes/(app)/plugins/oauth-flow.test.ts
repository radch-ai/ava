import { HTTPError } from 'ky'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { OAuthNotice } from '#lib/services/oauth'
import type { OAuthClientSetup } from '#lib/types/oauth'

vi.mock('#lib/services/oauth', () => ({
	prepareOAuth: vi.fn(),
	startOAuth: vi.fn()
}))

import { prepareOAuth, startOAuth } from '#lib/services/oauth'
import {
	connectOAuth,
	isPrefixConflict,
	startOAuthSetup
} from '#routes/plugins/oauth-flow'

const NOTES_SERVER_ID = '71db25de-e64b-49c1-b580-22b160ae00af'

const setup: OAuthClientSetup = {
	callbackUrl: 'https://ava.test/api/mcp/oauth/callback',
	issuer: 'https://provider.example'
}

function options() {
	const notices: OAuthNotice[] = []
	return {
		notices,
		returnTo: '/plugins/catalog',
		name: 'GitHub',
		onSetup: vi.fn(),
		onNotice: (notice: OAuthNotice) => notices.push(notice),
		navigate: vi.fn()
	}
}

beforeEach(() => vi.clearAllMocks())

describe('connectOAuth', () => {
	it('navigates to the prepared provider URL', async () => {
		const o = options()
		vi.mocked(prepareOAuth).mockResolvedValue({
			attemptId: 'a1',
			authorizeUrl: 'https://provider.example/authorize?state=x'
		})

		await connectOAuth({ catalogName: 'io.demo/x' }, o)

		expect(prepareOAuth).toHaveBeenCalledWith({
			catalogName: 'io.demo/x',
			returnTo: '/plugins/catalog'
		})
		expect(o.navigate).toHaveBeenCalledWith(
			'https://provider.example/authorize?state=x'
		)
		expect(o.onSetup).not.toHaveBeenCalled()
		expect(o.notices).toEqual([])
	})

	it('ignores a prepared provider URL after the user moved on', async () => {
		const o = { ...options(), mayProceed: () => false }
		vi.mocked(prepareOAuth).mockResolvedValue({
			attemptId: 'a5',
			authorizeUrl: 'https://provider.example/authorize?state=x'
		})

		await connectOAuth({ catalogName: 'io.demo/x' }, o)

		expect(o.navigate).not.toHaveBeenCalled()
		expect(o.onSetup).not.toHaveBeenCalled()
		expect(o.notices).toEqual([])
	})

	it('hands client setup to the dialog instead of navigating', async () => {
		const o = options()
		vi.mocked(prepareOAuth).mockResolvedValue({
			attemptId: 'a2',
			setup
		})

		await connectOAuth({ serverId: NOTES_SERVER_ID }, o)

		expect(o.onSetup).toHaveBeenCalledWith(setup, 'a2')
		expect(o.navigate).not.toHaveBeenCalled()
	})

	it('refuses a provider address that is not https', async () => {
		const o = options()
		vi.mocked(prepareOAuth).mockResolvedValue({
			attemptId: 'a3',
			authorizeUrl: 'http://provider.example/authorize'
		})

		await connectOAuth({ catalogName: 'io.demo/x' }, o)

		expect(o.navigate).not.toHaveBeenCalled()
		expect(o.notices).toEqual([
			{
				kind: 'error',
				message:
					'Connecting GitHub failed: The sign-in provider address must use https'
			}
		])
	})

	it('refuses a provider address with credentials', async () => {
		const o = options()
		vi.mocked(prepareOAuth).mockResolvedValue({
			attemptId: 'a4',
			authorizeUrl: 'https://user:pw@provider.example/authorize'
		})

		await connectOAuth({ catalogName: 'io.demo/x' }, o)

		expect(o.navigate).not.toHaveBeenCalled()
		expect(o.notices).toEqual([
			{
				kind: 'error',
				message:
					'Connecting GitHub failed: The sign-in provider address must use https'
			}
		])
	})

	it('reports a prepare failure with the plugin name and server message', async () => {
		const o = options()
		vi.mocked(prepareOAuth).mockRejectedValue(
			new Error("Sign-in must start from the page's own address")
		)

		await connectOAuth({ catalogName: 'io.demo/x' }, o)

		expect(o.navigate).not.toHaveBeenCalled()
		expect(o.notices).toEqual([
			{
				kind: 'error',
				message:
					"Connecting GitHub failed: Sign-in must start from the page's own address"
			}
		])
	})
})

describe('startOAuthSetup', () => {
	it('completes the setup and navigates', async () => {
		const o = options()
		vi.mocked(startOAuth).mockResolvedValue({
			authorizeUrl: 'https://provider.example/authorize?state=y'
		})

		await startOAuthSetup('a2', { clientId: 'app-1' }, { navigate: o.navigate })

		expect(startOAuth).toHaveBeenCalledWith('a2', { clientId: 'app-1' })
		expect(o.navigate).toHaveBeenCalledWith(
			'https://provider.example/authorize?state=y'
		)
	})

	it('ignores a started provider URL after the user moved on', async () => {
		const o = options()
		vi.mocked(startOAuth).mockResolvedValue({
			authorizeUrl: 'https://provider.example/authorize?state=y'
		})

		await startOAuthSetup(
			'a2',
			{ clientId: 'app-1' },
			{
				navigate: o.navigate,
				mayProceed: () => false
			}
		)

		expect(o.navigate).not.toHaveBeenCalled()
	})
})

describe('connectOAuth draft targets', () => {
	const request = {
		name: 'Draft Helper',
		url: 'https://draft.example/mcp',
		headers: { Authorization: '' }
	}

	it('sends the dialog body as the request target', async () => {
		const o = options()
		vi.mocked(prepareOAuth).mockResolvedValue({
			attemptId: 'a6',
			authorizeUrl: 'https://provider.example/authorize?state=x'
		})

		await connectOAuth({ request }, o)

		expect(prepareOAuth).toHaveBeenCalledWith({
			request,
			returnTo: '/plugins/catalog'
		})
	})

	it('rethrows a prefix conflict so the dialog can prefill it', async () => {
		const o = options()
		const conflict = new HTTPError(
			new Response(null, { status: 409 }),
			new Request('https://x.example/api/mcp/oauth/prepare'),
			{} as never
		)
		vi.mocked(prepareOAuth).mockRejectedValue(conflict)

		await expect(connectOAuth({ request }, o)).rejects.toBe(conflict)
		expect(isPrefixConflict(conflict)).toBe(true)
		expect(o.notices).toEqual([])
	})

	it('rejects when there is no banner to own the failure', async () => {
		const failure = new Error('Sign-in failed')
		vi.mocked(prepareOAuth).mockRejectedValue(failure)

		await expect(
			connectOAuth({ request }, { ...options(), onNotice: undefined })
		).rejects.toBe(failure)
	})
})
