import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as subagentService from '#lib/services/subagent'
import type { SubagentIdentity } from '#lib/types/agent'
import { goto, invalidate } from '$app/navigation'
import LayoutHost from './LayoutHost.svelte'

// The layout's sidebar never hits the network; the service layer is a
// spy.
vi.mock('#lib/services/subagent', () => ({
	createSubagent: vi.fn(),
	updateSubagentConfig: vi.fn(),
	deleteSubagent: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	invalidate: vi.fn(),
	goto: vi.fn()
}))

const { routeState, paramsState } = vi.hoisted(() => ({
	routeState: { id: '/(app)/subagents' } as { id: string },
	paramsState: {} as Record<string, string>
}))

vi.mock('$app/state', () => ({
	page: {
		get route() {
			return routeState
		},
		get params() {
			return paramsState
		}
	}
}))

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

const librarian: SubagentIdentity = {
	id: 'librarian',
	name: 'Librarian',
	icon: 'globe'
}

const archivist: SubagentIdentity = {
	id: 'archivist',
	name: 'Archivist',
	icon: 'pencil'
}

afterEach(() => {
	cleanup()
	vi.clearAllMocks()
	routeState.id = '/(app)/subagents'
	delete paramsState.id
})

describe('subagents layout sidebar structure', () => {
	it('renders the Subagents group and links each row to its page', async () => {
		render(LayoutHost, { subagents: [librarian] })

		await expect
			.element(page.getByText('Subagents', { exact: true }))
			.toBeVisible()
		const link = page.getByRole('link', { name: 'Librarian' })
		await expect.element(link).toBeVisible()
		await expect.element(link).toHaveAttribute('href', '/subagents/librarian')
	})

	it('the search input filters rows by name', async () => {
		render(LayoutHost, { subagents: [librarian, archivist] })

		const input = page.getByRole('searchbox', { name: 'Search subagents' })
		await input.fill('Arch')

		await expect
			.element(page.getByRole('link', { name: 'Archivist' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('link', { name: 'Librarian' }))
			.not.toBeInTheDocument()

		await input.fill('')
		await expect
			.element(page.getByRole('link', { name: 'Librarian' }))
			.toBeVisible()
	})

	it('states the empty case instead of a blank group', async () => {
		render(LayoutHost, { subagents: [] })

		await expect.element(page.getByText('No subagents yet.')).toBeVisible()
	})

	it('renders a failed load as an error line', async () => {
		render(LayoutHost, {
			subagents: [],
			subagentsError: 'Failed to load subagents'
		})

		await expect
			.element(page.getByText('Failed to load subagents'))
			.toBeVisible()
	})

	it('navigates to the in-page creation form from Add new subagent', async () => {
		render(LayoutHost, { subagents: [] })

		await page.getByRole('button', { name: 'Add new subagent' }).click()

		expect(goto).toHaveBeenCalledWith('/subagents/new')
		// The form is a full page, never a dialog.
		expect(page.getByRole('dialog').query()).toBeNull()
	})
})

describe('subagents layout sidebar row actions', () => {
	it('deletes only after the confirmation dialog', async () => {
		render(LayoutHost, { subagents: [librarian] })

		await page.getByRole('button', { name: 'Actions for Librarian' }).click()
		await page.getByRole('menuitem', { name: 'Delete' }).click()

		const dialog = page.getByRole('alertdialog', {
			name: 'Delete Librarian?'
		})
		await expect.element(dialog).toBeVisible()
		expect(subagentService.deleteSubagent).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Delete subagent' }).click()
		expect(subagentService.deleteSubagent).toHaveBeenCalledWith('librarian')
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('subagents:sidebar')
		)
	})

	it('leaves for the index when the open subagent is deleted', async () => {
		routeState.id = '/(app)/subagents/[id]'
		paramsState.id = 'librarian'
		render(LayoutHost, { subagents: [librarian] })

		await page.getByRole('button', { name: 'Actions for Librarian' }).click()
		await page.getByRole('menuitem', { name: 'Delete' }).click()
		await page.getByRole('button', { name: 'Delete subagent' }).click()

		await vi.waitFor(() =>
			expect(subagentService.deleteSubagent).toHaveBeenCalledWith('librarian')
		)
		await vi.waitFor(() => expect(goto).toHaveBeenCalledWith('/subagents'))
	})
})
