import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import ErrorPage from '#routes/plugins/+error.svelte'

const state = vi.hoisted(() => ({
	status: 502,
	message: 'Catalog unavailable'
}))
const invalidateAll = vi.hoisted(() => vi.fn(async () => {}))

vi.mock('$app/state', () => ({
	page: {
		get status() {
			return state.status
		},
		get error() {
			return { message: state.message }
		}
	}
}))
vi.mock('$app/navigation', () => ({ invalidateAll }))
vi.mock('$app/paths', () => ({
	resolve: (path: string) => path.replace(/^\/\(app\)/, '')
}))

// A failed detail load lands here inside the Plugins layout, so the
// Installed sidebar survives; a load error reruns its load, a client
// error is final and only offers the way back.
describe('plugins +error', () => {
	afterEach(() => {
		cleanup()
	})

	it('offers Retry for a load error and reruns the loads', async () => {
		state.status = 502
		state.message = 'Catalog unavailable'
		render(ErrorPage)

		await expect.element(page.getByText('Catalog unavailable')).toBeVisible()
		await page.getByRole('button', { name: 'Retry' }).click()
		expect(invalidateAll).toHaveBeenCalledTimes(1)
	})

	it('offers no Retry for a client error, only the way back', async () => {
		state.status = 404
		state.message = 'Catalog entry not found'
		render(ErrorPage)

		await expect
			.element(page.getByText('Catalog entry not found'))
			.toBeVisible()
		expect(page.getByRole('button', { name: 'Retry' }).query()).toBeNull()
		const back = page.getByRole('link', { name: 'Back to plugins' })
		await expect.element(back).toHaveAttribute('href', '/plugins/catalog')
	})
})
