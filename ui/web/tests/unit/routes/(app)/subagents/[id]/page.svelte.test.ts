import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as subagentService from '#lib/services/subagent'
import type {
	AgentSubagentMembership,
	AgentWithMembership,
	SubagentConfigWithIdentity,
	SubagentIdentity
} from '#lib/types/agent'
import SubagentPage from '#routes/subagents/[id]/+page.svelte'
import { invalidate } from '$app/navigation'

// The page talks to the subagent service only, including the Tools
// panel's own owner-bound operations.
vi.mock('#lib/services/subagent', () => ({
	createSubagent: vi.fn(),
	deleteSubagent: vi.fn(),
	getAgentSubagents: vi.fn(),
	getSubagentAgents: vi.fn(),
	getSubagentConfig: vi.fn(),
	getSubagents: vi.fn(),
	getSubagentTools: vi.fn(),
	setAgentSubagentEnabled: vi.fn(),
	toggleSubagentMcp: vi.fn(),
	toggleSubagentTool: vi.fn(),
	updateSubagentConfig: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	goto: vi.fn(),
	invalidate: vi.fn(),
	beforeNavigate: vi.fn()
}))

const identity: SubagentIdentity = {
	id: 'librarian',
	name: 'Librarian',
	icon: 'globe'
}

const config: SubagentConfigWithIdentity = {
	...identity,
	callingAgentDescription: 'Finds sources and returns cited findings',
	model: null,
	soul: { personality: 'Patient', identity: 'Research worker' },
	operatingInstructions: 'Cite sources',
	toolsContext: ''
}

function renderPage(
	overrides: Partial<{
		identity: SubagentIdentity
		config: SubagentConfigWithIdentity
		memberships: AgentWithMembership[]
		membershipsError: string | null
	}> = {}
) {
	return render(SubagentPage, {
		data: {
			agents: [],
			agentsError: null,
			subagents: [identity],
			subagentsError: null,
			identity,
			config,
			memberships: [
				{
					id: '_superagent',
					name: 'Ava',
					icon: 'message-square',
					enabled: false
				},
				{ id: 'research', name: 'Research', icon: 'globe', enabled: true }
			],
			membershipsError: null,
			...overrides
		}
	})
}

beforeEach(() => {
	vi.clearAllMocks()
})

afterEach(() => {
	cleanup()
})

describe('subagent detail page', () => {
	it('renders the identity header from the route data', async () => {
		renderPage()

		await expect
			.element(page.getByRole('heading', { name: 'Librarian' }))
			.toBeVisible()
		await expect.element(page.getByText('Subagent configuration')).toBeVisible()
	})

	it('prefills the editor from the stored configuration', async () => {
		renderPage()

		await expect.element(page.getByLabelText(/name/i)).toHaveValue('Librarian')

		await page.getByRole('button', { name: /soul/i }).click()
		await expect
			.element(page.getByPlaceholder(/describe the personality/i))
			.toHaveValue('Patient')
	})

	it('manages subagent-owned tools live, without a config PATCH', async () => {
		const tool = {
			id: 'duckduckgo_search',
			name: 'DuckDuckGo Search',
			description: 'Searches the web.',
			globalEnabled: true,
			locallyDisabled: false,
			kind: 'builtin' as const
		}
		vi.mocked(subagentService.getSubagentTools).mockResolvedValue({
			tools: [tool],
			servers: []
		})
		vi.mocked(subagentService.toggleSubagentTool).mockResolvedValue({
			tools: [{ ...tool, locallyDisabled: true }],
			servers: []
		})
		renderPage()

		await page.getByRole('button', { name: /^Tools$/ }).click()
		const sw = page.getByRole('switch', {
			name: 'Enable DuckDuckGo Search for this agent'
		})
		await expect.element(sw).toHaveAttribute('aria-checked', 'true')

		await sw.click()
		await vi.waitFor(() => {
			expect(subagentService.toggleSubagentTool).toHaveBeenCalledWith(
				'librarian',
				'duckduckgo_search',
				{ enabled: false }
			)
		})
		// Live switch: never part of the configuration Save.
		expect(subagentService.updateSubagentConfig).not.toHaveBeenCalled()
	})

	it('offers no Heartbeat, Cron Jobs, or User Context panels', async () => {
		renderPage()

		await expect
			.element(page.getByRole('button', { name: /soul/i }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: /calling agents/i }))
			.toBeVisible()
		expect(page.getByRole('button', { name: /^model$/i }).query()).toBeNull()
		expect(page.getByRole('button', { name: /heartbeat/i }).query()).toBeNull()
		expect(page.getByRole('button', { name: /cron jobs/i }).query()).toBeNull()
		expect(
			page.getByRole('button', { name: /user context/i }).query()
		).toBeNull()
	})

	it('patches only the changed field and refreshes the sidebar', async () => {
		vi.mocked(subagentService.updateSubagentConfig).mockResolvedValueOnce({
			...config,
			operatingInstructions: 'Cite every claim'
		})
		renderPage()

		await page.getByRole('button', { name: /operating instructions/i }).click()
		await page.getByPlaceholder(/operating rules/i).fill('Cite every claim')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(subagentService.updateSubagentConfig).toHaveBeenCalledWith(
				'librarian',
				{ operatingInstructions: 'Cite every claim' }
			)
		})
		expect(invalidate).toHaveBeenCalledWith('subagents:sidebar')
	})

	it('patches identity fields only when they changed', async () => {
		vi.mocked(subagentService.updateSubagentConfig).mockResolvedValueOnce({
			...config,
			name: 'Head Librarian'
		})
		renderPage()

		await page.getByLabelText(/name/i).fill('Head Librarian')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(subagentService.updateSubagentConfig).toHaveBeenCalledWith(
				'librarian',
				{ name: 'Head Librarian' }
			)
		})
	})

	it('patches the calling-agent description and an explicitly cleared model', async () => {
		vi.mocked(subagentService.updateSubagentConfig).mockResolvedValueOnce({
			...config,
			callingAgentDescription: 'New routing text',
			model: { id: 'gpt-4', providerId: 'p-openai' }
		})
		renderPage({
			config: {
				...config,
				model: { id: 'gpt-4', providerId: 'p-openai' }
			}
		})

		await page.getByRole('button', { name: /calling agents/i }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('New routing text')
		await page.getByLabelText(/use the calling agent's model/i).click()
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(subagentService.updateSubagentConfig).toHaveBeenCalledWith(
				'librarian',
				{ callingAgentDescription: 'New routing text', model: null }
			)
		})
	})

	it('patches a blank name and shows the server rejection', async () => {
		vi.mocked(subagentService.updateSubagentConfig).mockRejectedValueOnce(
			new Error('Subagent name is required')
		)
		renderPage()

		await page.getByLabelText(/name/i).fill('   ')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(subagentService.updateSubagentConfig).toHaveBeenCalledWith(
				'librarian',
				{ name: '' }
			)
		})
		await expect
			.element(page.getByText('Subagent name is required'))
			.toBeVisible()
	})

	it('renders the available agents with each agent’s stored state', async () => {
		renderPage()

		await expect
			.element(page.getByRole('heading', { name: 'Available to' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('switch', { name: 'Use Ava in Librarian' }))
			.not.toBeChecked()
		await expect
			.element(page.getByRole('switch', { name: 'Use Research in Librarian' }))
			.toBeChecked()
	})

	it('writes a membership toggle immediately, outside the configuration save', async () => {
		vi.mocked(subagentService.setAgentSubagentEnabled).mockResolvedValueOnce({
			agentId: '_superagent',
			subagentId: 'librarian',
			enabled: true
		})
		renderPage()

		await page.getByRole('switch', { name: 'Use Ava in Librarian' }).click()

		await vi.waitFor(() => {
			expect(subagentService.setAgentSubagentEnabled).toHaveBeenCalledWith(
				'_superagent',
				'librarian',
				true
			)
		})
		await expect
			.element(page.getByRole('switch', { name: 'Use Ava in Librarian' }))
			.toBeChecked()
		// Membership alone is not a configuration change.
		expect(subagentService.updateSubagentConfig).not.toHaveBeenCalled()
		expect(invalidate).not.toHaveBeenCalled()
	})

	it('keeps an unsaved prompt draft across a membership toggle', async () => {
		vi.mocked(subagentService.setAgentSubagentEnabled).mockResolvedValueOnce({
			agentId: '_superagent',
			subagentId: 'librarian',
			enabled: true
		})
		renderPage()

		await page.getByRole('button', { name: /operating instructions/i }).click()
		await page.getByPlaceholder(/operating rules/i).fill('Draft rules')
		await page.getByRole('switch', { name: 'Use Ava in Librarian' }).click()

		await vi.waitFor(() => {
			expect(subagentService.setAgentSubagentEnabled).toHaveBeenCalled()
		})
		await expect
			.element(page.getByPlaceholder(/operating rules/i))
			.toHaveValue('Draft rules')
	})

	it('rolls a failed toggle back and keeps other rows usable', async () => {
		const write = Promise.withResolvers<AgentSubagentMembership>()
		vi.mocked(subagentService.setAgentSubagentEnabled).mockImplementationOnce(
			() => write.promise
		)
		renderPage()

		const avaSwitch = page.getByRole('switch', { name: 'Use Ava in Librarian' })
		await avaSwitch.click()
		// The target shows while the request runs; only this row is held.
		await expect.element(avaSwitch).toBeChecked()
		await expect.element(avaSwitch).toBeDisabled()
		await expect
			.element(page.getByRole('switch', { name: 'Use Research in Librarian' }))
			.toBeEnabled()

		write.reject(new Error('Membership write failed'))

		await expect
			.element(page.getByText('Membership write failed'))
			.toBeVisible()
		await expect.element(avaSwitch).not.toBeChecked()
		await expect.element(avaSwitch).toBeEnabled()
	})

	it('shows a team read failure without pretending the team is empty', async () => {
		renderPage({ memberships: [], membershipsError: 'Team unavailable' })

		await expect.element(page.getByText('Team unavailable')).toBeVisible()
		expect(page.getByText('No agents yet.').query()).toBeNull()
	})

	it('adopts a failed then recovered team refetch while mounted', async () => {
		const view = renderPage()

		await expect
			.element(page.getByRole('switch', { name: 'Use Ava in Librarian' }))
			.toBeVisible()

		// A post-save invalidate re-runs the team read on the still-mounted
		// section: a failure must render as the section error, never as an
		// empty team.
		await view.rerender({
			data: {
				agents: [],
				agentsError: null,
				subagents: [identity],
				subagentsError: null,
				identity,
				config,
				memberships: [],
				membershipsError: 'Team refetch failed'
			}
		})

		await expect.element(page.getByText('Team refetch failed')).toBeVisible()
		expect(page.getByText('No agents yet.').query()).toBeNull()

		// A later successful refetch clears the banner and shows fresh rows.
		await view.rerender({
			data: {
				agents: [],
				agentsError: null,
				subagents: [identity],
				subagentsError: null,
				identity,
				config,
				memberships: [
					{
						id: '_superagent',
						name: 'Ava',
						icon: 'message-square',
						enabled: true
					}
				],
				membershipsError: null
			}
		})

		expect(page.getByText('Team refetch failed').query()).toBeNull()
		await expect
			.element(page.getByRole('switch', { name: 'Use Ava in Librarian' }))
			.toBeChecked()
	})

	it('re-baselines the editor when the route switches to another subagent', async () => {
		const view = renderPage()

		await expect
			.element(page.getByRole('textbox', { name: 'Name' }))
			.toHaveValue('Librarian')

		// The route stays mounted across subagents; only the data prop
		// changes, exactly like a sidebar switch in the running app.
		const scribe: SubagentConfigWithIdentity = {
			id: 'scribe',
			name: 'Scribe',
			icon: 'pencil',
			callingAgentDescription: 'Transcribes meetings faithfully',
			model: null,
			soul: { personality: 'Terse', identity: 'Writer' },
			operatingInstructions: 'Transcribe faithfully',
			toolsContext: ''
		}
		await view.rerender({
			data: {
				agents: [],
				agentsError: null,
				subagents: [identity, scribe],
				subagentsError: null,
				identity: scribe,
				config: scribe,
				memberships: [],
				membershipsError: null
			}
		})

		await expect
			.element(page.getByRole('textbox', { name: 'Name' }))
			.toHaveValue('Scribe')
	})
})
