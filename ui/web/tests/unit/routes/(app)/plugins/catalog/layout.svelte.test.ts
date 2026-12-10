import { tick } from 'svelte'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { OAuthNotice } from '#lib/services/oauth'
import { type ConnectOptions, connectOAuth } from '#routes/plugins/oauth-flow'
import CatalogLayoutHost from './CatalogLayoutHost.svelte'
import { pageUrl } from './url-state.svelte.ts'

vi.mock('$app/state', async () => {
	// vi.mock factories are hoisted above the file's imports, so the
	// helper can only be reached at call time.
	const { pageUrl } = await import('./url-state.svelte.ts')
	return {
		page: {
			get url() {
				return pageUrl.url
			},
			get route() {
				return {
					id:
						pageUrl.url.pathname === '/plugins/catalog'
							? '/(app)/plugins/catalog'
							: '/(app)/plugins/catalog/[slugid]'
				}
			}
		}
	}
})

vi.mock('$app/paths', () => ({
	resolve: (path: string) => path.replace(/^\/\(app\)/, '')
}))

vi.mock('$app/navigation', () => ({
	goto: vi.fn(),
	invalidate: vi.fn()
}))

// The layout renders the return banner; the flow itself stays a spy.
vi.mock('#routes/plugins/oauth-flow', async (importOriginal) => ({
	...(await importOriginal()),
	connectOAuth: vi.fn()
}))

beforeEach(() => {
	pageUrl.url = new URL('http://ava.test/plugins/catalog')
})
afterEach(cleanup)

const CLIENT_SETUP = {
	callbackUrl: 'https://ava.test/api/mcp/oauth/callback',
	issuer: 'https://provider.example'
}
const setupHeading = () =>
	page.getByRole('heading', { name: 'Finish sign-in setup' })

describe('catalog layout feedback', () => {
	it('renders the named failure the callback returned with', async () => {
		pageUrl.url = new URL(
			'http://ava.test/plugins/catalog?oauth_error=denied&oauth_name=GitHub'
		)
		render(CatalogLayoutHost)

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('Connecting GitHub failed: Sign-in was declined.')
	})

	it('names the plugin for a detail-page return too', async () => {
		pageUrl.url = new URL(
			'http://ava.test/plugins/catalog/aW8?oauth_error=expired&oauth_name=GitHub'
		)
		render(CatalogLayoutHost)

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent(
				'Connecting GitHub failed: The sign-in attempt expired. Try again.'
			)
	})

	it('renders nothing without a return marker', async () => {
		render(CatalogLayoutHost)

		expect(page.getByRole('alert').query()).toBeNull()
		expect(page.getByRole('status').query()).toBeNull()
	})

	it('shows a failure the flow reports before leaving', async () => {
		vi.mocked(connectOAuth).mockImplementationOnce(async (_target, options) => {
			options.onNotice?.({
				kind: 'error',
				message: 'Connecting Alpha failed: Sign-in failed.'
			})
		})
		render(CatalogLayoutHost)

		await page.getByRole('button', { name: 'probe connect' }).click()

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('Connecting Alpha failed: Sign-in failed.')
	})

	it('drops a local failure when the location changes', async () => {
		vi.mocked(connectOAuth).mockImplementationOnce(async (_target, options) => {
			options.onNotice?.({
				kind: 'error',
				message: 'Connecting Alpha failed: Sign-in failed.'
			})
		})
		render(CatalogLayoutHost)
		await page.getByRole('button', { name: 'probe connect' }).click()
		await expect.element(page.getByRole('alert')).toBeVisible()

		pageUrl.url = new URL('http://ava.test/plugins/catalog/stripe')

		await expect.element(page.getByRole('alert')).not.toBeInTheDocument()
		// Going back does not bring it back.
		pageUrl.url = new URL('http://ava.test/plugins/catalog')
		await tick()
		expect(page.getByRole('alert').query()).toBeNull()
	})

	it('ignores a failure that lands after the location changed', async () => {
		let report: ((notice: OAuthNotice) => void) | undefined
		vi.mocked(connectOAuth).mockImplementationOnce(async (_target, options) => {
			report = options.onNotice
		})
		render(CatalogLayoutHost)
		await page.getByRole('button', { name: 'probe connect' }).click()

		pageUrl.url = new URL('http://ava.test/plugins/catalog/stripe')
		await tick()
		report?.({
			kind: 'error',
			message: 'Connecting Alpha failed: Sign-in failed.'
		})
		await tick()

		expect(page.getByRole('alert').query()).toBeNull()
	})

	it('closes the setup dialog when the location changes', async () => {
		vi.mocked(connectOAuth).mockImplementationOnce(async (_target, options) => {
			options.onSetup(CLIENT_SETUP, 'a1')
		})
		render(CatalogLayoutHost)
		await page.getByRole('button', { name: 'probe connect' }).click()
		await expect.element(setupHeading()).toBeVisible()

		pageUrl.url = new URL('http://ava.test/plugins/catalog/stripe')

		await expect.element(setupHeading()).not.toBeInTheDocument()
	})

	it('ignores a setup handover that lands after the location changed', async () => {
		let handOver!: ConnectOptions['onSetup']
		vi.mocked(connectOAuth).mockImplementationOnce(async (_target, options) => {
			handOver = options.onSetup
		})
		render(CatalogLayoutHost)
		await page.getByRole('button', { name: 'probe connect' }).click()

		pageUrl.url = new URL('http://ava.test/plugins/catalog/stripe')
		await tick()
		handOver(CLIENT_SETUP, 'a1')
		await tick()

		expect(setupHeading().query()).toBeNull()
	})

	it('drops a URL-derived notice when the location changes', async () => {
		pageUrl.url = new URL(
			'http://ava.test/plugins/catalog?oauth_error=denied&oauth_name=GitHub'
		)
		render(CatalogLayoutHost)
		await expect.element(page.getByRole('alert')).toBeVisible()

		pageUrl.url = new URL('http://ava.test/plugins/catalog')

		await vi.waitFor(() => expect(page.getByRole('alert').query()).toBeNull())
	})

	it('opens the setup dialog when the flow hands one over', async () => {
		vi.mocked(connectOAuth).mockImplementationOnce(async (_target, options) => {
			options.onSetup(
				{
					callbackUrl: 'https://ava.test/api/mcp/oauth/callback',
					issuer: 'https://provider.example'
				},
				'a1'
			)
		})
		render(CatalogLayoutHost)

		await page.getByRole('button', { name: 'probe connect' }).click()

		await expect
			.element(page.getByRole('heading', { name: 'Finish sign-in setup' }))
			.toBeVisible()
		await expect
			.element(page.getByText('https://provider.example', { exact: true }))
			.toBeVisible()
	})
})

describe('catalog layout signIn', () => {
	it('signs the dialog draft in and surfaces the rejection', async () => {
		vi.mocked(connectOAuth).mockRejectedValue(new Error('Sign-in failed'))

		render(CatalogLayoutHost)
		await page.getByRole('button', { name: 'probe sign-in' }).click()

		await vi.waitFor(() =>
			expect(connectOAuth).toHaveBeenCalledWith(
				{ request: expect.objectContaining({ name: 'Draft Helper' }) },
				expect.objectContaining({
					returnTo: '/plugins/catalog',
					name: 'Draft Helper',
					mayProceed: expect.any(Function)
				})
			)
		)
		const options = vi.mocked(connectOAuth).mock.calls.at(-1)?.[1]
		expect(options?.onNotice).toBeUndefined()
		await expect
			.element(page.getByTestId('signin-failure'))
			.toHaveTextContent('Sign-in failed')
	})
})
