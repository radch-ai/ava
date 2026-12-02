import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { OAuthNotice } from '#lib/services/oauth'
import type { OAuthClientSetup } from '#lib/types/oauth'

vi.mock('#lib/services/oauth', () => ({
	prepareOAuth: vi.fn(),
	startOAuth: vi.fn()
}))

import { prepareOAuth, startOAuth } from '#lib/services/oauth'
import { connectOAuth, startOAuthSetup } from '#routes/plugins/oauth-flow'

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
			authorizeUrl: 'https://provider.example/authorize?state=x',
			name: 'GitHub'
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
			authorizeUrl: 'https://provider.example/authorize?state=x',
			name: 'GitHub'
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
			setup,
			name: 'Notes'
		})

		await connectOAuth({ serverId: 'notes-mcp' }, o)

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
