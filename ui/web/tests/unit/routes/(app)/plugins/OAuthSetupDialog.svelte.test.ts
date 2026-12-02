import { HTTPError } from 'ky'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page, userEvent } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { OAuthNotice } from '#lib/services/oauth'
import type { OAuthClientSetup } from '#lib/types/oauth'

vi.mock('#lib/services/oauth', () => ({
	prepareOAuth: vi.fn(),
	startOAuth: vi.fn()
}))

import { startOAuth } from '#lib/services/oauth'
import OAuthSetupDialog from '#routes/plugins/OAuthSetupDialog.svelte'
import OAuthSetupHost from './OAuthSetupHost.svelte'

const setup: OAuthClientSetup = {
	callbackUrl: 'https://ava.test/api/mcp/oauth/callback',
	issuer: 'https://provider.example'
}

function renderDialog(overrides: Record<string, unknown> = {}) {
	const onnotice = vi.fn<(notice: OAuthNotice) => void>()
	const navigate = vi.fn<(url: string) => void>()
	render(OAuthSetupDialog, {
		open: true,
		setup,
		attemptId: 'a2',
		name: 'Notes MCP',
		onnotice,
		navigate,
		...overrides
	})
	return { onnotice, navigate }
}

beforeEach(() => vi.clearAllMocks())
afterEach(cleanup)

describe('OAuthSetupDialog', () => {
	it('shows the provider and the exact callback as text, not inputs', async () => {
		renderDialog()

		// The user registers this callback at the provider, so both
		// addresses must be readable and never editable.
		await expect
			.element(page.getByText('Provider', { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByText(setup.issuer, { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByText('Callback URL', { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByText(setup.callbackUrl, { exact: true }))
			.toBeVisible()
		for (const name of ['Provider', 'Callback URL']) {
			expect(page.getByRole('textbox', { name }).query()).toBeNull()
		}
	})

	it('submits the client and navigates on success', async () => {
		vi.mocked(startOAuth).mockResolvedValue({
			authorizeUrl: 'https://provider.example/authorize?state=y'
		})
		const { navigate } = renderDialog()

		await page.getByLabelText('Client ID').fill('app-1')
		await page.getByLabelText('Client secret (optional)').fill('s3cr3t')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		await vi.waitFor(() =>
			expect(startOAuth).toHaveBeenCalledWith('a2', {
				clientId: 'app-1',
				clientSecret: 's3cr3t'
			})
		)
		await vi.waitFor(() =>
			expect(navigate).toHaveBeenCalledWith(
				'https://provider.example/authorize?state=y'
			)
		)
	})

	it('finishes without navigating when the page moved on during the start', async () => {
		vi.mocked(startOAuth).mockResolvedValue({
			authorizeUrl: 'https://provider.example/authorize?state=y'
		})
		const { navigate } = renderDialog({ mayProceed: () => false })

		await page.getByLabelText('Client ID').fill('app-1')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		// The start completes — the dialog closes — but the tab stays.
		await vi.waitFor(() =>
			expect(
				page.getByRole('button', { name: 'Continue to sign-in' }).query()
			).toBeNull()
		)
		expect(navigate).not.toHaveBeenCalled()
	})

	it('requires a client id without calling the server', async () => {
		renderDialog()

		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('Enter the client ID the provider issued.')
		expect(startOAuth).not.toHaveBeenCalled()
	})

	it('keeps a rejected client setup open with its message', async () => {
		const rejected = new HTTPError(
			new Response(
				JSON.stringify({ message: 'These client credentials do not match' }),
				{
					status: 400,
					headers: { 'Content-Type': 'application/json' }
				}
			),
			new Request('http://ava.test/api/mcp/oauth/attempts/a2/start'),
			// ky types require a normalized request; only the
			// status decides how the dialog treats the failure.
			{} as never
		)
		// The api client's beforeError hook carries the server message.
		rejected.message = 'These client credentials do not match'
		vi.mocked(startOAuth).mockRejectedValue(rejected)
		const { onnotice } = renderDialog()

		await page.getByLabelText('Client ID').fill('app-1')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('These client credentials do not match')
		expect(onnotice).not.toHaveBeenCalled()
		await expect.element(page.getByRole('dialog')).toBeVisible()
	})

	it('closes and reports a failure that is not a rejected credential', async () => {
		vi.mocked(startOAuth).mockRejectedValue(new Error('provider down'))
		const { onnotice } = renderDialog()

		await page.getByLabelText('Client ID').fill('app-1')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		await vi.waitFor(() => expect(page.getByRole('dialog').query()).toBeNull())
		expect(onnotice).toHaveBeenCalledWith({
			kind: 'error',
			message: 'Connecting Notes MCP failed: provider down'
		})
	})

	it('omits a blank client secret from the payload', async () => {
		vi.mocked(startOAuth).mockResolvedValue({
			authorizeUrl: 'https://provider.example/authorize?state=y'
		})
		renderDialog()

		await page.getByLabelText('Client ID').fill('app-1')
		await page.getByLabelText('Client secret (optional)').fill('   ')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		await vi.waitFor(() =>
			expect(startOAuth).toHaveBeenCalledWith('a2', { clientId: 'app-1' })
		)
	})

	it('clears the write-only secret when the dialog is dismissed', async () => {
		render(OAuthSetupHost, { setup, navigate: vi.fn() })
		await page.getByRole('button', { name: 'open setup' }).click()
		await page.getByLabelText('Client secret (optional)').fill('secret-a')

		await userEvent.keyboard('{Escape}')
		await vi.waitFor(() => expect(page.getByRole('dialog').query()).toBeNull())

		await page.getByRole('button', { name: 'open setup' }).click()
		await expect
			.element(page.getByLabelText('Client secret (optional)'))
			.toHaveValue('')
	})

	it('stays open while the start is still in flight', async () => {
		vi.mocked(startOAuth).mockImplementation(() => new Promise(() => {}))
		renderDialog()

		await page.getByLabelText('Client ID').fill('app-1')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()
		await userEvent.keyboard('{Escape}')

		await expect.element(page.getByRole('dialog')).toBeVisible()
	})

	it('starts a reopened dialog from empty fields', async () => {
		vi.mocked(startOAuth).mockResolvedValue({
			authorizeUrl: 'https://provider.example/authorize?state=y'
		})
		render(OAuthSetupHost, { setup, navigate: vi.fn() })

		await page.getByRole('button', { name: 'open setup' }).click()
		await page.getByLabelText('Client ID').fill('client-a')
		await page.getByLabelText('Client secret (optional)').fill('secret-a')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()
		await vi.waitFor(() => expect(page.getByRole('dialog').query()).toBeNull())

		await page.getByRole('button', { name: 'open setup' }).click()
		await expect.element(page.getByLabelText('Client ID')).toHaveValue('')
		await expect
			.element(page.getByLabelText('Client secret (optional)'))
			.toHaveValue('')
		expect(page.getByRole('alert').query()).toBeNull()
	})
})
