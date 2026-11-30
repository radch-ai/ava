import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as subagentService from '#lib/services/subagent'
import NewSubagentPage from '#routes/subagents/new/+page.svelte'
import { goto, invalidate } from '$app/navigation'

// The creation page talks to the subagent service only.
vi.mock('#lib/services/subagent', () => ({
	createSubagent: vi.fn(),
	getSubagentConfig: vi.fn(),
	getSubagents: vi.fn(),
	updateSubagentConfig: vi.fn(),
	deleteSubagent: vi.fn()
}))

// The editor's Tools panel imports these modules; the subagent form never
// fetches agent tools, so the mocks only keep module init quiet.
vi.mock('#lib/services/agent/config', () => ({
	getAgentTools: vi.fn(),
	toggleAgentMcp: vi.fn(),
	toggleAgentTool: vi.fn(),
	getCronJobs: vi.fn(),
	createCronJob: vi.fn(),
	updateCronJob: vi.fn(),
	deleteCronJob: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	goto: vi.fn(),
	invalidate: vi.fn(),
	beforeNavigate: vi.fn()
}))

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

const mockInvalidate = vi.mocked(invalidate)

beforeEach(() => {
	vi.clearAllMocks()
})

afterEach(() => {
	cleanup()
})

describe('New Subagent page', () => {
	it('renders the page heading and the creation form, not a dialog', async () => {
		render(NewSubagentPage)

		await expect
			.element(page.getByRole('heading', { name: 'New Subagent' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Create Subagent' }))
			.toBeVisible()
		expect(page.getByRole('dialog').query()).toBeNull()
	})

	it('shows only subagent fields — no Heartbeat, Cron Jobs, or User Context', async () => {
		render(NewSubagentPage)

		await expect
			.element(page.getByRole('button', { name: /^name$/i }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: /soul/i }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: /operating instructions/i }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: /^Tools$/ }))
			.toBeVisible()
		expect(page.getByRole('button', { name: /heartbeat/i }).query()).toBeNull()
		expect(page.getByRole('button', { name: /cron jobs/i }).query()).toBeNull()
		expect(
			page.getByRole('button', { name: /user context/i }).query()
		).toBeNull()
	})

	it('creates the subagent and navigates to its detail page', async () => {
		const mockCreate = vi.mocked(subagentService.createSubagent)
		mockCreate.mockResolvedValueOnce({ id: 'research-bot' })
		render(NewSubagentPage)

		await page.getByLabelText(/name/i).fill('Research Bot')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		// The whole configuration is posted; the server derives the id.
		expect(mockCreate).toHaveBeenCalledWith(
			expect.objectContaining({ name: 'Research Bot' })
		)
		// No heartbeat field rides the payload: subagents have none.
		expect(mockCreate.mock.calls[0][0]).not.toHaveProperty('heartbeat')
		expect(mockInvalidate).toHaveBeenCalledWith('subagents:sidebar')
		expect(mockInvalidate.mock.invocationCallOrder[0]).toBeLessThan(
			vi.mocked(goto).mock.invocationCallOrder[0]
		)
		await vi.waitFor(() => {
			expect(goto).toHaveBeenCalledWith('/subagents/research-bot')
		})
	})

	it('does not create when the name is empty', async () => {
		render(NewSubagentPage)

		await page.getByRole('button', { name: 'Create Subagent' }).click()

		expect(subagentService.createSubagent).not.toHaveBeenCalled()
	})

	it('surfaces an invalid name in the editor banner without posting', async () => {
		render(NewSubagentPage)

		await page.getByLabelText(/name/i).fill('Bad  Name')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		expect(subagentService.createSubagent).not.toHaveBeenCalled()
		await expect
			.element(
				page.getByText(
					'Invalid subagent name: use letters, digits and single spaces only'
				)
			)
			.toBeVisible()
	})

	it('shows the service failure in the editor banner and stays put', async () => {
		vi.mocked(subagentService.createSubagent).mockRejectedValueOnce(
			new Error('A subagent named "Librarian" already exists')
		)
		render(NewSubagentPage)

		await page.getByLabelText(/name/i).fill('Librarian')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		await expect
			.element(page.getByText('A subagent named "Librarian" already exists'))
			.toBeVisible()
		expect(mockInvalidate).not.toHaveBeenCalled()
		expect(goto).not.toHaveBeenCalled()
	})
})
