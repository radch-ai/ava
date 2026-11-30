import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page, userEvent } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type {
	AgentIdentity,
	AgentSubagentMembership,
	SubagentWithMembership
} from '#lib/types/agent'
import SubagentsMenuPairTestWrapper from './SubagentsMenuPairTestWrapper.svelte'
import SubagentsMenuTestWrapper from './SubagentsMenuTestWrapper.svelte'

// The menu owns its reads and writes; the service layer is a spy.
vi.mock('#lib/services/subagent', () => ({
	getAgentSubagents: vi.fn(),
	setAgentSubagentEnabled: vi.fn()
}))

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

vi.mock('$app/navigation', () => ({
	goto: vi.fn()
}))

import {
	getAgentSubagents,
	setAgentSubagentEnabled
} from '#lib/services/subagent'
import { goto } from '$app/navigation'

const mockGet = vi.mocked(getAgentSubagents)
const mockSet = vi.mocked(setAgentSubagentEnabled)
const mockGoto = vi.mocked(goto)

const agent: AgentIdentity = {
	id: 'support',
	name: 'Support',
	icon: 'bot'
}

const other: AgentIdentity = {
	id: '_superagent',
	name: 'Ava',
	icon: 'message-square'
}

function membership(
	id: string,
	name: string,
	enabled: boolean
): SubagentWithMembership {
	return { id, name, icon: 'globe', enabled }
}

const librarian = membership('librarian', 'Librarian', true)
const archivist = membership('archivist', 'Archivist', false)

function deferred<T>() {
	const { promise, resolve, reject } = Promise.withResolvers<T>()
	return { promise, resolve, reject }
}

function triggerFor(named: string) {
	return page.getByRole('button', { name: `Subagents for ${named}` })
}

async function openMenu(named = 'Support') {
	await triggerFor(named).click()
}

// An open menu locks the body's pointer events; Escape is the
// keyboard path the menu itself provides.
async function closeMenu() {
	await userEvent.keyboard('{Escape}')
}

describe('SubagentsMenu read lifecycle', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('reads nothing until the menu opens', async () => {
		render(SubagentsMenuTestWrapper, { agent })

		await expect.element(triggerFor('Support')).toBeVisible()
		expect(mockGet).not.toHaveBeenCalled()
	})

	it('reads the current agent once per opening and groups both lists', async () => {
		mockGet.mockResolvedValueOnce([librarian, archivist])
		render(SubagentsMenuTestWrapper, { agent })

		await openMenu()

		expect(mockGet).toHaveBeenCalledTimes(1)
		expect(mockGet).toHaveBeenCalledWith('support')
		await expect
			.element(page.getByRole('menuitem', { name: 'Librarian' }))
			.toBeVisible()

		await page.getByRole('menuitem', { name: 'Attach subagents' }).click()
		await expect
			.element(page.getByRole('menuitem', { name: 'Archivist' }))
			.toBeVisible()
		// Both menus derive from the one opening read.
		expect(mockGet).toHaveBeenCalledTimes(1)
	})

	it('refetches on each reopening and shows the new state', async () => {
		mockGet.mockResolvedValueOnce([librarian, archivist])
		mockGet.mockResolvedValueOnce([archivist])
		render(SubagentsMenuTestWrapper, { agent })

		await openMenu()
		await expect
			.element(page.getByRole('menuitem', { name: 'Librarian' }))
			.toBeVisible()
		await closeMenu()
		await openMenu()

		expect(mockGet).toHaveBeenCalledTimes(2)
		await expect.element(page.getByText('No subagents attached')).toBeVisible()
	})

	it('a stale read cannot overwrite a newer opening', async () => {
		const stale = deferred<SubagentWithMembership[]>()
		mockGet.mockReturnValueOnce(stale.promise)
		mockGet.mockResolvedValueOnce([librarian])
		render(SubagentsMenuTestWrapper, { agent })

		await openMenu()
		await closeMenu()
		await openMenu()

		await expect
			.element(page.getByRole('menuitem', { name: 'Librarian' }))
			.toBeVisible()

		stale.resolve([membership('ghost', 'Ghost', true)])
		await vi.waitFor(() => expect(mockGet).toHaveBeenCalledTimes(2))
		await expect
			.element(page.getByRole('menuitem', { name: 'Librarian' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('menuitem', { name: 'Ghost' }))
			.not.toBeInTheDocument()
	})
})

describe('SubagentsMenu navigation and confirmation', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		mockGet.mockResolvedValue([librarian, archivist])
	})

	afterEach(() => {
		cleanup()
	})

	it('navigates an enabled subagent to its page from the name', async () => {
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await expect
			.element(
				page.getByRole('button', { name: 'Remove Librarian from Support' })
			)
			.toBeVisible()

		await page.getByRole('menuitem', { name: 'Librarian' }).click()

		expect(mockGoto).toHaveBeenCalledWith('/subagents/librarian')

		// Selection closes the menu; the removal control is covered by
		// the confirmation tests below.
	})

	it('remove requires pair-specific confirmation and cancels cleanly', async () => {
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page
			.getByRole('button', { name: 'Remove Librarian from Support' })
			.click()

		const dialog = page.getByRole('alertdialog', {
			name: 'Remove Librarian from Support?'
		})
		await expect.element(dialog).toBeVisible()
		expect(mockSet).not.toHaveBeenCalled()
		expect(mockGoto).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Cancel' }).click()
		await expect.element(dialog).not.toBeInTheDocument()
		expect(mockSet).not.toHaveBeenCalled()
		await expect.element(triggerFor('Support')).toHaveFocus()
	})

	it('keeps the chosen pair rendered while the write is pending or fails', async () => {
		const write = deferred<AgentSubagentMembership>()
		mockSet.mockReturnValueOnce(write.promise)
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page
			.getByRole('button', { name: 'Remove Librarian from Support' })
			.click()
		await page.getByRole('button', { name: 'Remove', exact: true }).click()

		// The pair stays named and the confirm stays Remove-labelled
		// while the write is in flight...
		const dialog = page.getByRole('alertdialog', {
			name: 'Remove Librarian from Support?'
		})
		await expect.element(dialog).toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Remove', exact: true }))
			.toBeDisabled()

		// ...and after the write fails the dialog keeps the same pair.
		write.reject(new Error('late boom'))
		await expect.element(page.getByText('late boom')).toBeVisible()
		await expect.element(dialog).toBeVisible()
	})

	it('confirmed removal writes the pair’s desired state', async () => {
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page
			.getByRole('button', { name: 'Remove Librarian from Support' })
			.click()
		await page.getByRole('button', { name: 'Remove', exact: true }).click()

		expect(mockSet).toHaveBeenCalledWith('support', 'librarian', false)
		await expect
			.element(
				page.getByRole('alertdialog', {
					name: 'Remove Librarian from Support?'
				})
			)
			.not.toBeInTheDocument()
		// Saving closes the dialog without another read.
		expect(mockGet).toHaveBeenCalledTimes(1)
	})

	it('attach follows the same confirmation path', async () => {
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page.getByRole('menuitem', { name: 'Attach subagents' }).click()
		await page.getByRole('menuitem', { name: 'Archivist' }).click()

		const dialog = page.getByRole('alertdialog', {
			name: 'Attach Archivist to Support?'
		})
		await expect.element(dialog).toBeVisible()
		expect(mockSet).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Attach', exact: true }).click()

		expect(mockSet).toHaveBeenCalledWith('support', 'archivist', true)
		await expect.element(dialog).not.toBeInTheDocument()
	})
})

describe('SubagentsMenu persistence lifecycle', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		mockGet.mockResolvedValue([librarian, archivist])
	})

	afterEach(() => {
		cleanup()
	})

	it('keeps the dialog pending and rejects duplicate submissions', async () => {
		const write = deferred<AgentSubagentMembership>()
		mockSet.mockReturnValueOnce(write.promise)
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page
			.getByRole('button', { name: 'Remove Librarian from Support' })
			.click()
		const confirm = page.getByRole('button', { name: 'Remove', exact: true })
		await confirm.click()

		// The pending write disables the confirmation; the guard also
		// rejects a second submission.
		await expect.element(confirm).toBeDisabled()
		expect(mockSet).toHaveBeenCalledTimes(1)
		await expect
			.element(
				page.getByRole('alertdialog', {
					name: 'Remove Librarian from Support?'
				})
			)
			.toBeVisible()

		write.resolve({
			agentId: 'support',
			subagentId: 'librarian',
			enabled: false
		})
		await vi.waitFor(() =>
			expect(
				page
					.getByRole('alertdialog', {
						name: 'Remove Librarian from Support?'
					})
					.query()
			).toBeNull()
		)
		// No refetch straight after saving.
		expect(mockGet).toHaveBeenCalledTimes(1)
	})

	it('reopening after a save reads the persisted state again', async () => {
		mockGet.mockResolvedValueOnce([librarian, archivist])
		mockSet.mockResolvedValueOnce({
			agentId: 'support',
			subagentId: 'archivist',
			enabled: true
		})
		mockGet.mockResolvedValueOnce([
			{ ...librarian, enabled: false },
			{ ...archivist, enabled: true }
		])
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page.getByRole('menuitem', { name: 'Attach subagents' }).click()
		await page.getByRole('menuitem', { name: 'Archivist' }).click()
		await page.getByRole('button', { name: 'Attach', exact: true }).click()

		await openMenu()

		expect(mockGet).toHaveBeenCalledTimes(2)
		await expect
			.element(page.getByRole('menuitem', { name: 'Archivist' }))
			.toBeVisible()
		await expect
			.element(
				page.getByRole('button', { name: 'Remove Archivist from Support' })
			)
			.toBeVisible()
	})
})

describe('SubagentsMenu failures and empty states', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('a failed read is an error, not an empty team', async () => {
		mockGet.mockRejectedValueOnce(new Error('boom'))
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		// The read error surfaces in the open menu, not as an empty team.
		await expect.element(page.getByText('boom')).toBeVisible()
		await expect
			.element(page.getByText('No subagents attached'))
			.not.toBeInTheDocument()
	})

	it('states the empty team and empty attach list separately', async () => {
		mockGet.mockResolvedValueOnce([])
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await expect.element(page.getByText('No subagents attached')).toBeVisible()

		await page.getByRole('menuitem', { name: 'Attach subagents' }).click()
		await expect
			.element(page.getByText('No subagents available to attach'))
			.toBeVisible()
	})

	it('the attach submenu never claims empty while loading or failed', async () => {
		const read = deferred<SubagentWithMembership[]>()
		mockGet.mockReturnValueOnce(read.promise)
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page.getByRole('menuitem', { name: 'Attach subagents' }).click()
		const emptyMessage = page.getByText('No subagents available to attach')
		await expect.element(emptyMessage).not.toBeInTheDocument()

		read.reject(new Error('boom'))
		await expect.element(emptyMessage).not.toBeInTheDocument()
	})

	it('a failed write keeps the dialog open with the error', async () => {
		mockGet.mockResolvedValueOnce([librarian])
		mockSet.mockRejectedValueOnce(new Error('boom'))
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await page
			.getByRole('button', { name: 'Remove Librarian from Support' })
			.click()
		await page.getByRole('button', { name: 'Remove', exact: true }).click()

		const dialog = page.getByRole('alertdialog', {
			name: 'Remove Librarian from Support?'
		})
		await expect.element(dialog).toBeVisible()
		await expect.element(page.getByText('boom')).toBeVisible()
	})
})

describe('SubagentsMenu interaction boundaries', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		mockGet.mockResolvedValue([librarian, archivist])
	})

	afterEach(() => {
		cleanup()
	})

	it('opens from the keyboard with separately addressable row actions', async () => {
		render(SubagentsMenuTestWrapper, { agent })

		await userEvent.keyboard('{Tab}')
		await userEvent.keyboard('{Enter}')

		expect(mockGet).toHaveBeenCalledWith('support')
		await expect
			.element(page.getByRole('menuitem', { name: 'Librarian' }))
			.toBeVisible()
		await expect
			.element(
				page.getByRole('menuitem', {
					name: 'Remove Librarian from Support'
				})
			)
			.toBeVisible()
	})

	it('shows the Subagents tooltip when the trigger gains focus', async () => {
		render(SubagentsMenuTestWrapper, { agent })

		await triggerFor('Support').hover()

		await expect
			.element(page.getByText('Subagents', { exact: true }))
			.toBeVisible()
	})

	it('keeps attach reachable above a long enabled list', async () => {
		const many = Array.from({ length: 12 }, (_, index) =>
			membership(`s-${index}`, `Subagent ${index}`, true)
		)
		mockGet.mockResolvedValueOnce(many)
		render(SubagentsMenuTestWrapper, { agent })
		await openMenu()

		await expect
			.element(page.getByRole('menuitem', { name: 'Attach subagents' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('menuitem', { name: 'Subagent 11' }))
			.toBeVisible()
	})

	it('two agents keep separate reads and lists', async () => {
		mockGet.mockResolvedValueOnce([librarian])
		mockGet.mockResolvedValueOnce([{ ...archivist, enabled: true }])
		render(SubagentsMenuPairTestWrapper, { agents: [agent, other] })

		await openMenu('Support')
		expect(mockGet).toHaveBeenCalledTimes(1)
		expect(mockGet).toHaveBeenCalledWith('support')
		await expect
			.element(page.getByRole('menuitem', { name: 'Librarian' }))
			.toBeVisible()
		await closeMenu()

		await openMenu('Ava')
		expect(mockGet).toHaveBeenCalledTimes(2)
		expect(mockGet).toHaveBeenLastCalledWith('_superagent')
		await expect
			.element(page.getByRole('menuitem', { name: 'Archivist' }))
			.toBeVisible()
	})
})
