import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import { authStore } from '#lib/auth'
import type { AgentIdentity } from '#lib/types/agent'
import AppSidebarTestWrapper from './AppSidebarTestWrapper.svelte'
import { setRoute } from './route-state.svelte'

// Mock stores and modules
vi.mock('$app/state', async () => {
	const { routeState } = await import('./route-state.svelte')
	return {
		page: {
			get route() {
				return routeState
			},
			get params() {
				return routeState.params
			}
		}
	}
})

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(
				/\[([a-zA-Z]+)\]/g,
				(_, key: string) => params?.[key] ?? `[${key}]`
			) || '/'
}))

vi.mock('#lib/config', () => ({
	APP_NAME: 'TestApp'
}))

vi.mock('#lib/auth', () => ({
	authStore: { logout: vi.fn() }
}))

vi.mock('#lib/types/agent', () => ({
	SUPERAGENT_AGENT: {
		id: '_superagent',
		name: 'Ava',
		icon: 'message-square'
	}
}))

// Mock localStorage
const localStorageMock = {
	getItem: vi.fn(),
	setItem: vi.fn(),
	removeItem: vi.fn(),
	clear: vi.fn()
}
vi.stubGlobal('localStorage', localStorageMock)

function createMockAgents(
	overrides: Partial<AgentIdentity>[] = []
): AgentIdentity[] {
	return [
		{
			id: 'support',
			name: 'Support',
			icon: 'bot',
			...overrides[0]
		},
		{
			id: 'analyst',
			name: 'Analyst',
			icon: 'chart-column',
			...overrides[1]
		}
	]
}

function renderSidebar(agents: AgentIdentity[] = createMockAgents()) {
	return render(AppSidebarTestWrapper, { props: { agents } })
}

function collapseButton() {
	return page.getByRole('button', { name: /collapse sidebar/i }).first()
}

function expandButton() {
	return page.getByRole('button', { name: /expand sidebar/i }).first()
}

describe('AppSidebar', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		localStorageMock.getItem.mockReturnValue(null)
		setRoute('/')
	})

	afterEach(async () => {
		cleanup()
	})

	describe('rendering', () => {
		it('renders app name when sidebar is open', async () => {
			renderSidebar()

			await expect
				.element(page.getByRole('heading', { name: 'TestApp' }))
				.toBeVisible()
		})

		it('renders superagent agent link', async () => {
			renderSidebar()

			await expect.element(page.getByText('Chat with Ava')).toBeVisible()
		})

		it('renders agents section', async () => {
			renderSidebar()

			await expect
				.element(page.getByText('Agents', { exact: true }))
				.toBeVisible()
			await expect.element(page.getByText('Support')).toBeVisible()
			await expect.element(page.getByText('Analyst')).toBeVisible()
		})

		it('renders New Agent button', async () => {
			renderSidebar()

			await expect.element(page.getByText('New Agent')).toBeVisible()
		})

		it('renders a secondary Manage Subagents button below New Agent', async () => {
			renderSidebar()

			const manage = page.getByRole('link', { name: 'Manage Subagents' })
			await expect.element(manage).toBeVisible()
			await expect.element(manage).toHaveAttribute('href', '/subagents')
			// Secondary variant, not the default New Agent styling.
			await expect.element(manage).toHaveClass(/bg-secondary/)

			// Directly below the New Agent button in the same menu.
			const newAgent = page.getByRole('link', { name: 'New Agent' })
			const manageBox = manage.element().getBoundingClientRect()
			const newAgentBox = newAgent.element().getBoundingClientRect()
			expect(manageBox.top).toBeGreaterThan(newAgentBox.top)
		})
	})

	describe('footer logout', () => {
		it('renders a logout button with an accessible name', async () => {
			renderSidebar()

			await expect
				.element(page.getByRole('button', { name: 'Sign Out' }))
				.toBeVisible()
		})

		it('logs out when the logout button is clicked', async () => {
			renderSidebar()

			await page.getByRole('button', { name: 'Sign Out' }).click()

			expect(vi.mocked(authStore.logout)).toHaveBeenCalledTimes(1)
		})
	})

	describe('navigation', () => {
		it('highlights superagent link when on the superagent page', async () => {
			setRoute('/(app)/agent/[agentId]', { agentId: '_superagent' })
			const { container } = renderSidebar()

			// superagent link should be active
			const superagentLink = container.querySelector(
				'a[href="/agent/_superagent"]'
			)
			expect(superagentLink).toBeInTheDocument()
			expect(
				superagentLink?.closest('[data-active="true"]')
			).toBeInTheDocument()
		})

		it('highlights agent link when on agent page', async () => {
			setRoute('/(app)/agent/[agentId]', { agentId: 'support' })
			const { container } = renderSidebar()

			// Support link should be active
			const supportLink = container.querySelector('a[href="/agent/support"]')
			expect(supportLink).toBeInTheDocument()
			expect(supportLink?.closest('[data-active="true"]')).toBeInTheDocument()
		})

		it('highlights New Agent button when on new agent page', async () => {
			setRoute('/(app)/agent/new')
			renderSidebar()

			const newAgentButton = page.getByRole('link', { name: /new agent/i })
			// Should have full opacity when active
			await expect.element(newAgentButton).not.toHaveClass(/hover:opacity-100/)
		})
	})

	describe('sidebar collapse/expand', () => {
		it('toggles sidebar when collapse button is clicked', async () => {
			renderSidebar()

			// App name should be visible initially
			await expect.element(page.getByText('TestApp')).toBeVisible()

			// Click collapse button
			await collapseButton().click()

			// App name should be hidden when collapsed
			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()
		})

		it('saves collapsed state to localStorage', async () => {
			renderSidebar()

			await collapseButton().click()

			expect(localStorageMock.setItem).toHaveBeenCalledWith(
				'testapp-sidebar-state',
				'collapsed'
			)
		})

		it('removes collapsed state from localStorage when expanded', async () => {
			renderSidebar()

			// First collapse
			await collapseButton().click()

			// Then expand
			await expandButton().click()

			expect(localStorageMock.removeItem).toHaveBeenCalledWith(
				'testapp-sidebar-state'
			)
		})
	})

	describe('empty state', () => {
		it('renders correctly with no agents', async () => {
			renderSidebar([])

			// Should still show superagent and New Agent button
			await expect.element(page.getByText('Chat with Ava')).toBeVisible()
			await expect.element(page.getByText('New Agent')).toBeVisible()

			// Agents section should be empty
			await expect.element(page.getByText('Support')).not.toBeInTheDocument()
		})
	})

	describe('agent links', () => {
		it('generates correct links for agents', async () => {
			renderSidebar()

			const supportLink = page.getByRole('link', { name: 'Support' })
			await expect
				.element(supportLink)
				.toHaveAttribute('href', '/agent/support')

			const analystLink = page.getByRole('link', { name: 'Analyst' })
			await expect
				.element(analystLink)
				.toHaveAttribute('href', '/agent/analyst')
		})
	})

	describe('localStorage integration', () => {
		it('initializes sidebar as collapsed when localStorage has collapsed state', async () => {
			localStorageMock.getItem.mockReturnValue('collapsed')

			renderSidebar()

			// App name should be hidden (collapsed state)
			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()
		})

		it('initializes sidebar as open when localStorage is empty', async () => {
			localStorageMock.getItem.mockReturnValue(null)

			renderSidebar()

			// App name should be visible (open state)
			await expect.element(page.getByText('TestApp')).toBeVisible()
		})
	})

	describe('management view collapse', () => {
		it('collapses on entry without writing the persisted store', async () => {
			renderSidebar()
			await expect.element(page.getByText('TestApp')).toBeVisible()

			setRoute('/(app)/subagents')

			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()
			expect(localStorageMock.setItem).not.toHaveBeenCalled()
		})

		it('leaves a manual expand alone when switching between management views', async () => {
			setRoute('/(app)/subagents')
			renderSidebar()
			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()

			await expandButton().click()
			await expect.element(page.getByText('TestApp')).toBeVisible()

			setRoute('/(app)/plugins')

			await expect.element(page.getByText('TestApp')).toBeVisible()
		})

		it('restores the persisted preference when leaving a management view', async () => {
			renderSidebar()
			setRoute('/(app)/subagents')
			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()

			setRoute('/(app)/agent/[agentId]', { agentId: 'support' })

			await expect.element(page.getByText('TestApp')).toBeVisible()
		})

		it('honors a collapse the user chose mid-view when leaving', async () => {
			renderSidebar()
			setRoute('/(app)/subagents')
			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()

			// Mid-view the user expands, then collapses again.
			await expandButton().click()
			await expect.element(page.getByText('TestApp')).toBeVisible()
			await collapseButton().click()
			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()

			// The store now says collapsed; leaving must not force-expand.
			localStorageMock.getItem.mockReturnValue('collapsed')
			setRoute('/(app)/agent/[agentId]', { agentId: 'support' })

			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()
		})
	})

	describe('keyboard shortcut', () => {
		it('toggles and persists like the header button', async () => {
			renderSidebar()
			await expect.element(page.getByText('TestApp')).toBeVisible()

			window.dispatchEvent(
				new KeyboardEvent('keydown', { key: 'b', ctrlKey: true })
			)

			await expect.element(page.getByText('TestApp')).not.toBeInTheDocument()
			expect(localStorageMock.setItem).toHaveBeenCalledWith(
				'testapp-sidebar-state',
				'collapsed'
			)
		})
	})
})
