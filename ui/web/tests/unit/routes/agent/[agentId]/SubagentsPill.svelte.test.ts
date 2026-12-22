import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { RunningSubagent } from '#lib/types/agent'

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

import SubagentsPill from '#routes/agent/[agentId]/SubagentsPill.svelte'

const first: RunningSubagent = {
	executionId: 'exec-1',
	subagentId: 'researcher',
	subagentName: 'Researcher',
	initialPrompt: 'compare providers',
	model: 'child-model'
}

const second: RunningSubagent = {
	executionId: 'exec-2',
	subagentId: 'librarian',
	subagentName: 'Librarian',
	initialPrompt: 'find sources',
	model: 'child-model'
}

describe('SubagentsPill', () => {
	afterEach(() => {
		cleanup()
	})

	it('shows the count and opens one row per running subagent', async () => {
		render(SubagentsPill, { runs: [first, second], onStop: vi.fn() })

		const trigger = page.getByRole('button', { name: '2 subagents' })
		await expect.element(trigger).toBeVisible()
		await trigger.click()

		await expect.element(page.getByText('compare providers')).toBeVisible()
		await expect.element(page.getByText('find sources')).toBeVisible()
		await expect.element(page.getByText('Researcher')).toBeVisible()
		await expect.element(page.getByText('Librarian')).toBeVisible()
		await expect.element(page.getByText('child-model').first()).toBeVisible()

		const link = (await page.getByText('compare providers').element()).closest(
			'a'
		)
		expect(link?.getAttribute('href')).toContain('/subagents/researcher')
	})

	it('stops one subagent from its row', async () => {
		const onStop = vi.fn()
		render(SubagentsPill, { runs: [first, second], onStop })

		await page.getByRole('button', { name: '2 subagents' }).click()
		await page.getByRole('button', { name: 'Stop Researcher' }).click()

		expect(onStop).toHaveBeenCalledTimes(1)
		expect(onStop).toHaveBeenCalledWith('exec-1')
	})

	it('reads one subagent in the singular', async () => {
		render(SubagentsPill, { runs: [first], onStop: vi.fn() })

		await expect
			.element(page.getByRole('button', { name: '1 subagent' }))
			.toBeVisible()
	})
})
