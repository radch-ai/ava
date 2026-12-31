import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { RunningTask } from '#lib/types/agent'
import TasksPill from '#routes/agent/[agentId]/TasksPill.svelte'

const first: RunningTask = {
	taskId: 'task-1',
	kind: 'subagent',
	subagentName: 'Researcher',
	initialPrompt: 'compare providers',
	model: 'child-model'
}

const second: RunningTask = {
	taskId: 'task-2',
	kind: 'subagent',
	subagentName: 'Librarian',
	initialPrompt: 'find sources',
	model: 'child-model'
}

describe('TasksPill', () => {
	afterEach(() => {
		cleanup()
	})

	it('shows the count and opens one row per running task', async () => {
		render(TasksPill, { tasks: [first, second], onStop: vi.fn() })

		const trigger = page.getByRole('button', { name: '2 tasks running' })
		await expect.element(trigger).toBeVisible()
		expect(
			trigger.element().querySelector('[data-testid="tasks-spinner"]')
		).not.toBeNull()
		await trigger.click()

		await expect.element(page.getByText('compare providers')).toBeVisible()
		await expect.element(page.getByText('find sources')).toBeVisible()
		await expect.element(page.getByText('Researcher')).toBeVisible()
		await expect.element(page.getByText('Librarian')).toBeVisible()
		await expect.element(page.getByText('child-model').first()).toBeVisible()
		expect(page.getByRole('link').elements()).toHaveLength(0)
	})

	it('stops one task from its row', async () => {
		const onStop = vi.fn()
		render(TasksPill, { tasks: [first, second], onStop })

		await page.getByRole('button', { name: '2 tasks running' }).click()
		await page.getByRole('button', { name: 'Stop Researcher' }).click()

		expect(onStop).toHaveBeenCalledTimes(1)
		expect(onStop).toHaveBeenCalledWith('task-1')
	})

	it('reads one task in the singular', async () => {
		render(TasksPill, { tasks: [first], onStop: vi.fn() })

		await expect
			.element(page.getByRole('button', { name: '1 task running' }))
			.toBeVisible()
	})
})
