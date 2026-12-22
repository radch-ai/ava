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
	getSubagentTools: vi.fn(),
	updateSubagentConfig: vi.fn(),
	deleteSubagent: vi.fn(),
	toggleSubagentMcp: vi.fn(),
	toggleSubagentTool: vi.fn()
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
			.element(page.getByRole('button', { name: /calling agents/i }))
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

	it('shows the create-first placeholder before the subagent exists', async () => {
		render(NewSubagentPage)

		await page.getByRole('button', { name: /^Tools$/ }).click()
		await expect
			.element(page.getByText('Create the subagent first, then manage tools'))
			.toBeVisible()
		expect(subagentService.getSubagentTools).not.toHaveBeenCalled()
	})

	it('creates the subagent and navigates to its detail page', async () => {
		const mockCreate = vi.mocked(subagentService.createSubagent)
		mockCreate.mockResolvedValueOnce({
			id: '3f2b9c1e-8a4d-4c7e-9f1a-2b5d8e6c0a3f'
		})
		render(NewSubagentPage)

		await page.getByLabelText(/name/i).fill('Research Bot')
		await page.getByRole('button', { name: /calling agents/i }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		// The whole configuration is posted; the server mints the id.
		expect(mockCreate).toHaveBeenCalledWith(
			expect.objectContaining({
				name: 'Research Bot',
				callingAgentDescription: 'Researches topics',
				model: null
			})
		)
		// No heartbeat field rides the payload: subagents have none.
		expect(mockCreate.mock.calls[0][0]).not.toHaveProperty('heartbeat')
		expect(mockInvalidate).toHaveBeenCalledWith('subagents:sidebar')
		expect(mockInvalidate.mock.invocationCallOrder[0]).toBeLessThan(
			vi.mocked(goto).mock.invocationCallOrder[0]
		)
		await vi.waitFor(() => {
			expect(goto).toHaveBeenCalledWith(
				'/subagents/3f2b9c1e-8a4d-4c7e-9f1a-2b5d8e6c0a3f'
			)
		})
	})

	it('posts a blank name and shows the server rejection', async () => {
		vi.mocked(subagentService.createSubagent).mockRejectedValueOnce(
			new Error('Subagent name is required')
		)
		render(NewSubagentPage)

		await page.getByLabelText(/name/i).fill('   ')
		await page.getByRole('button', { name: /calling agents/i }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		expect(subagentService.createSubagent).toHaveBeenCalledWith(
			expect.objectContaining({ name: '' })
		)
		await expect
			.element(page.getByText('Subagent name is required'))
			.toBeVisible()
		expect(goto).not.toHaveBeenCalled()
	})

	it('shows the service failure in the editor banner and stays put', async () => {
		vi.mocked(subagentService.createSubagent).mockRejectedValueOnce(
			new Error('A subagent named "Librarian" already exists')
		)
		render(NewSubagentPage)

		await page.getByLabelText(/name/i).fill('Librarian')
		await page.getByRole('button', { name: /calling agents/i }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		await expect
			.element(page.getByText('A subagent named "Librarian" already exists'))
			.toBeVisible()
		expect(mockInvalidate).not.toHaveBeenCalled()
		expect(goto).not.toHaveBeenCalled()
	})
})
