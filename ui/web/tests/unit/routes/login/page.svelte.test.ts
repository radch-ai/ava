import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'

const mocks = vi.hoisted(() => ({
	getServerOrigin: vi.fn<() => Promise<string | null>>(),
	saveServerOrigin: vi.fn(),
	submitToken: vi.fn(),
	goto: vi.fn(),
	reloadDocument: vi.fn()
}))

vi.mock('#lib/services/tauri', () => ({
	nativeTransport: true,
	getServerOrigin: mocks.getServerOrigin,
	saveServerOrigin: mocks.saveServerOrigin
}))

vi.mock('#lib/auth', () => ({
	authStore: {
		submitToken: mocks.submitToken
	}
}))

vi.mock('$app/navigation', () => ({ goto: mocks.goto }))
vi.mock('$app/paths', () => ({ resolve: (path: string) => path }))

import LoginPage from '../../../../src/routes/login/+page.svelte'

function renderLogin() {
	return render(LoginPage, { reloadDocument: mocks.reloadDocument })
}

async function signInButton() {
	return page.getByRole('button', { name: 'Sign in' })
}

beforeEach(() => {
	vi.clearAllMocks()
	mocks.getServerOrigin.mockResolvedValue(null)
	mocks.saveServerOrigin.mockResolvedValue({
		origin: 'http://127.0.0.1:8080',
		changed: true
	})
	mocks.submitToken.mockResolvedValue(undefined)
	mocks.goto.mockResolvedValue(undefined)
	localStorage.clear()
})

afterEach(() => {
	cleanup()
	localStorage.clear()
})

describe('login server picker', () => {
	it('requires a selected server in native mode', async () => {
		renderLogin()
		const wrapper = (
			await page.getByRole('button', { name: 'Sign in' }).element()
		).closest('.h-svh')
		expect(wrapper).not.toBeNull()
		expect(wrapper?.classList.contains('pb-20')).toBe(true)

		await expect.element(page.getByText('Logging into server:')).toBeVisible()
		await expect
			.element(
				page.getByRole('button', { name: /Logging into server: Not set/ })
			)
			.toBeVisible()
		await page.getByLabelText('Access token').fill('secret-token')
		await expect.element(await signInButton()).toBeDisabled()
		expect(mocks.getServerOrigin).toHaveBeenCalledTimes(1)
	})

	it('opens an upward server menu and opens the URL editor', async () => {
		renderLogin()
		await expect
			.element(page.getByRole('button', { name: /Logging into server:/ }))
			.toBeVisible()

		await page
			.getByRole('button', { name: /Logging into server: Not set/ })
			.click()
		await expect
			.element(page.getByRole('menuitem', { name: 'Enter server URL…' }))
			.toBeVisible()
		const embedded = page.getByRole('menuitem', {
			name: 'Embedded server · Coming soon'
		})
		await expect.element(embedded).toBeVisible()
		await expect.element(embedded).toHaveAttribute('aria-disabled', 'true')

		await page.getByRole('menuitem', { name: 'Enter server URL…' }).click()
		await expect.element(page.getByRole('dialog')).toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: 'Server address' }))
			.toBeVisible()
	})

	it('saves and shows a selected address without signing in or reloading', async () => {
		renderLogin()
		await page.getByLabelText('Access token').fill('secret-token')
		await page
			.getByRole('button', { name: /Logging into server: Not set/ })
			.click()
		await page.getByRole('menuitem', { name: 'Enter server URL…' }).click()
		await page.getByLabelText('Server URL').fill('http://127.0.0.1:8080')
		await page.getByRole('button', { name: 'Save' }).click()

		await expect
			.element(
				page.getByRole('button', {
					name: /Logging into server: http:\/\/127\.0\.0\.1:8080/
				})
			)
			.toBeVisible()
		expect(mocks.saveServerOrigin).toHaveBeenCalledWith('http://127.0.0.1:8080')
		expect(mocks.submitToken).not.toHaveBeenCalled()
		expect(mocks.reloadDocument).not.toHaveBeenCalled()
		await expect.element(await signInButton()).toBeEnabled()
	})

	it('keeps the existing address and shows the error for an invalid edit', async () => {
		mocks.getServerOrigin.mockResolvedValue('https://ava.example.com')
		mocks.saveServerOrigin.mockRejectedValue(
			new Error('Use HTTPS for servers outside this computer.')
		)
		renderLogin()
		await expect
			.element(
				page.getByRole('button', {
					name: /Logging into server: https:\/\/ava\.example\.com/
				})
			)
			.toBeVisible()
		await page.getByRole('button', { name: /Logging into server:/ }).click()
		await page.getByRole('menuitem', { name: 'Enter server URL…' }).click()
		const input = page.getByLabelText('Server URL')
		await expect.element(input).toHaveValue('https://ava.example.com')
		await input.fill('http://192.168.1.8:8080')
		await page.getByRole('button', { name: 'Save' }).click()

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('Use HTTPS for servers outside this computer.')
		await expect.element(page.getByRole('dialog')).toBeVisible()
		expect(mocks.reloadDocument).not.toHaveBeenCalled()
		await page.getByRole('button', { name: 'Cancel' }).click()
		await expect
			.element(
				page.getByRole('button', {
					name: /Logging into server: https:\/\/ava\.example\.com/
				})
			)
			.toBeVisible()
	})

	it('clears model overrides and reloads login when switching servers', async () => {
		mocks.getServerOrigin.mockResolvedValue('https://one.example')
		mocks.saveServerOrigin.mockResolvedValue({
			origin: 'https://two.example',
			changed: true
		})
		localStorage.setItem('ava.model.agent-1', '{"id":"gpt"}')
		localStorage.setItem('other', 'keep')
		renderLogin()
		await expect
			.element(
				page.getByRole('button', {
					name: /Logging into server: https:\/\/one\.example/
				})
			)
			.toBeVisible()
		await page.getByRole('button', { name: /Logging into server:/ }).click()
		await page.getByRole('menuitem', { name: 'Enter server URL…' }).click()
		await page.getByLabelText('Server URL').fill('https://two.example')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() =>
			expect(mocks.reloadDocument).toHaveBeenCalledWith('/login')
		)
		expect(localStorage.getItem('ava.model.agent-1')).toBeNull()
		expect(localStorage.getItem('other')).toBe('keep')
		expect(mocks.submitToken).not.toHaveBeenCalled()
	})
	it('recovers from a stored-address read error by saving a new server', async () => {
		mocks.getServerOrigin.mockRejectedValue(
			new Error('The saved server address is invalid. Choose a server URL.')
		)
		renderLogin()
		await expect
			.element(
				page.getByRole('button', { name: /Logging into server: Not set/ })
			)
			.toBeVisible()
		await expect
			.element(
				page.getByText(
					'The saved server address is invalid. Choose a server URL.'
				)
			)
			.toBeVisible()
		await page
			.getByRole('button', { name: /Logging into server: Not set/ })
			.click()
		await page.getByRole('menuitem', { name: 'Enter server URL…' }).click()
		await page.getByLabelText('Server URL').fill('http://127.0.0.1:8080')
		await page.getByRole('button', { name: 'Save' }).click()
		await expect
			.element(
				page.getByRole('button', {
					name: /Logging into server: http:\/\/127\.0\.0\.1:8080/
				})
			)
			.toBeVisible()
		expect(
			page
				.getByText('The saved server address is invalid. Choose a server URL.')
				.query()
		).toBeNull()
	})
})
