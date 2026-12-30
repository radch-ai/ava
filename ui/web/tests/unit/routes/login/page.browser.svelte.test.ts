import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'

const mocks = vi.hoisted(() => ({
	getServerOrigin: vi.fn<() => Promise<string | null>>(),
	saveServerOrigin: vi.fn(),
	submitToken: vi.fn(),
	goto: vi.fn()
}))

vi.mock('#lib/services/tauri', () => ({
	nativeTransport: false,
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

beforeEach(() => {
	vi.clearAllMocks()
	mocks.getServerOrigin.mockResolvedValue(null)
	mocks.submitToken.mockResolvedValue(undefined)
	mocks.goto.mockResolvedValue(undefined)
	localStorage.clear()
})

afterEach(() => {
	cleanup()
	localStorage.clear()
})

describe('login page in a browser', () => {
	it('leaves the browser sign-in form unchanged', async () => {
		render(LoginPage)
		const wrapper = (
			await page.getByRole('button', { name: 'Sign in' }).element()
		).closest('.h-svh')
		expect(wrapper).not.toBeNull()
		expect(wrapper?.classList.contains('pb-20')).toBe(false)
		await page.getByLabelText('Access token').fill('browser-token')
		expect(page.getByText('Logging into server:').query()).toBeNull()
		const button = page.getByRole('button', { name: 'Sign in' })
		await expect.element(button).toBeEnabled()
		expect(mocks.getServerOrigin).not.toHaveBeenCalled()
		await button.click()
		await vi.waitFor(() =>
			expect(mocks.submitToken).toHaveBeenCalledWith('browser-token')
		)
		expect(mocks.goto).toHaveBeenCalledWith('/(app)')
	})
})
