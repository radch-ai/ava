import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { AgentConfigWithIdentity, AgentIdentity } from '#lib/types/agent'
import AgentHeaderPairTestWrapper from './AgentHeaderPairTestWrapper.svelte'
import AgentHeaderTestWrapper from './AgentHeaderTestWrapper.svelte'

const superagent: AgentIdentity = {
	id: '_superagent',
	name: 'Ava',
	icon: 'message-square'
}

const agent: AgentIdentity = {
	id: 'support',
	name: 'Support',
	icon: 'bot'
}

function createDefaultTestConfig(
	identity: AgentIdentity = agent
): AgentConfigWithIdentity {
	return {
		...identity,
		soul: { personality: '', identity: '' },
		userContext: '',
		operatingInstructions: '',
		toolsContext: '',
		heartbeat: {
			enabled: false,
			duration: '1hr',
			content: '',
			model: undefined
		}
	}
}

vi.mock('$app/navigation', () => ({
	goto: vi.fn(),
	invalidate: vi.fn(),
	beforeNavigate: vi.fn()
}))

describe('AgentHeader', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	describe('rendering', () => {
		it('renders the agent name and icon', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig()
			})

			await expect.element(page.getByText('Support')).toBeVisible()
		})

		it('renders the settings control with an accessible name', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig()
			})

			await expect
				.element(page.getByRole('button', { name: 'Open agent configuration' }))
				.toBeVisible()
		})

		it('renders the subagents control with an accessible name', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig()
			})

			await expect
				.element(page.getByRole('button', { name: 'Subagents for Support' }))
				.toBeVisible()
		})

		it('renders the subagents control for the seeded agent too', async () => {
			render(AgentHeaderTestWrapper, {
				agent: superagent,
				configuration: createDefaultTestConfig(superagent)
			})

			await expect
				.element(page.getByRole('button', { name: 'Subagents for Ava' }))
				.toBeVisible()
		})

		it('renders one header per agent without sharing state', async () => {
			render(AgentHeaderPairTestWrapper, {
				agents: [agent, superagent],
				configurations: [
					createDefaultTestConfig(agent),
					createDefaultTestConfig(superagent)
				]
			})

			await expect.element(page.getByText('Support')).toBeVisible()
			await expect.element(page.getByText('Ava')).toBeVisible()
		})
	})

	describe('tab switcher', () => {
		it('renders tabs for a user-created agent', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig()
			})

			await expect
				.element(page.getByRole('tab', { name: 'Conversation' }))
				.toBeVisible()
			await expect
				.element(page.getByRole('tab', { name: 'Activity' }))
				.toBeVisible()
		})

		it('renders tabs for the seeded agent too', async () => {
			render(AgentHeaderTestWrapper, {
				agent: superagent,
				configuration: createDefaultTestConfig(superagent)
			})

			await expect
				.element(page.getByRole('tab', { name: 'Conversation' }))
				.toBeVisible()
			await expect
				.element(page.getByRole('tab', { name: 'Activity' }))
				.toBeVisible()
		})

		it('marks the active tab selected', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig(),
				activeTab: 'activity'
			})

			await expect
				.element(page.getByRole('tab', { name: 'Activity' }))
				.toHaveAttribute('aria-selected', 'true')
		})

		it('calls onTabChange when the other tab is clicked', async () => {
			const onTabChange = vi.fn()
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig(),
				activeTab: 'conversation',
				onTabChange
			})

			await page.getByRole('tab', { name: 'Activity' }).click()

			expect(onTabChange).toHaveBeenCalledWith('activity')
		})

		it('keeps the active tab keyboard-focusable and disables it as a target', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig(),
				activeTab: 'conversation'
			})

			const active = page.getByRole('tab', { name: 'Conversation' })
			await expect.element(active).toHaveAttribute('tabindex', '0')
			await expect.element(active).toBeDisabled()

			const inactive = page.getByRole('tab', { name: 'Activity' })
			await expect.element(inactive).toHaveAttribute('tabindex', '-1')
			await expect.element(inactive).toBeEnabled()
		})
	})

	describe('settings sheet', () => {
		it('opens the configuration sheet with the loaded configuration', async () => {
			render(AgentHeaderTestWrapper, {
				agent,
				configuration: createDefaultTestConfig()
			})

			await page
				.getByRole('button', { name: 'Open agent configuration' })
				.click()

			await expect.element(page.getByText('Agent Configuration')).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /user context/i }))
				.toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /cron jobs/i }))
				.toBeVisible()
		})

		it('keeps each agent’s override independent', async () => {
			render(AgentHeaderPairTestWrapper, {
				agents: [agent, superagent],
				configurations: [
					createDefaultTestConfig(agent),
					createDefaultTestConfig(superagent)
				]
			})

			const settings = page.getByRole('button', {
				name: 'Open agent configuration'
			})
			await settings.first().click()

			await expect.element(page.getByText('Agent Configuration')).toBeVisible()
		})
	})
})
