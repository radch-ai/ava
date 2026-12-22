import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import StopDrawer from '#routes/agent/[agentId]/StopDrawer.svelte'

describe('StopDrawer', () => {
	afterEach(() => {
		cleanup()
	})

	it('names the running subagents and stops them all', async () => {
		const onStopThem = vi.fn()
		render(StopDrawer, {
			names: ['Researcher', 'Librarian'],
			onStopThem
		})

		await expect
			.element(page.getByText('Subagents still running: Researcher, Librarian'))
			.toBeVisible()
		await page.getByRole('button', { name: 'Stop them' }).click()
		expect(onStopThem).toHaveBeenCalledTimes(1)
	})
})
