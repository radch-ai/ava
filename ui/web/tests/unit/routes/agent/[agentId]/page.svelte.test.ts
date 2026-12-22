import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type {
	ActivityFeed,
	AgentActivityItem,
	AgentThread
} from '#lib/services/agent'
import type { AgentConfigWithIdentity, AgentIdentity } from '#lib/types/agent'
import AgentPageTestWrapper from './AgentPageTestWrapper.svelte'

const capturedSockets = vi.hoisted(() => ({
	onEvent: [] as ((event: { type: string; data: unknown }) => void)[],
	onState: [] as ((state: string) => void)[]
}))

vi.mock('#lib/services/agent/ws', () => ({
	// The conversation store owns its socket directly from this
	// module; the fake keeps every test off the network and records
	// the callbacks so a test can feed runtime events.
	createAgentSocket: vi.fn(
		(
			_agentId: string,
			onEvent: (event: { type: string; data: unknown }) => void,
			onState: (state: string) => void
		) => {
			capturedSockets.onEvent.push(onEvent)
			capturedSockets.onState.push(onState)
			return {
				sendPrompt: vi.fn(),
				sendNow: vi.fn(),
				editBegin: vi.fn(),
				editUpdate: vi.fn(),
				sendInterrupt: vi.fn(),
				sendStopSubagent: vi.fn(),
				close: vi.fn()
			}
		}
	)
}))

vi.mock('#lib/services/agent', async (importOriginal) => {
	const actual = await importOriginal<typeof import('#lib/services/agent')>()
	return {
		...actual,
		getAgentActivityFeed: vi.fn(),
		mergePastFeed: vi.fn()
	}
})

// The catalog stays deterministically unloaded: the page's phantom
// selection revert never fires, so a stored model survives for
// switch-scoping assertions.
vi.mock('#lib/services/providers', () => ({
	getModels: vi.fn().mockRejectedValue(new Error('catalog unavailable in test'))
}))

import { getAgentActivityFeed, mergePastFeed } from '#lib/services/agent'

const mockGetAgentActivityFeed = vi.mocked(getAgentActivityFeed)
const mockMergePastFeed = vi.mocked(mergePastFeed)

const support: AgentIdentity = {
	id: 'support',
	name: 'Support',
	icon: 'bot'
}

const analyst: AgentIdentity = {
	id: 'analyst',
	name: 'Analyst',
	icon: 'chart-column'
}

function configurationFor(agent: AgentIdentity): AgentConfigWithIdentity {
	return {
		...agent,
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

function createActivityItem(
	overrides: Partial<AgentActivityItem> = {}
): AgentActivityItem {
	return {
		id: '1',
		createdAt: new Date().toISOString(),
		action: 'Test action',
		status: 'completed',
		triggeredBy: 'cron',
		...overrides
	}
}

function createActivityFeed(
	overrides: Partial<ActivityFeed> = {}
): ActivityFeed {
	return {
		items: [],
		nextCursor: null,
		...overrides
	}
}

function createThread(overrides: Partial<AgentThread> = {}): AgentThread {
	return {
		items: [],
		nextCursor: null,
		threadId: 'thread-1',
		...overrides
	}
}

function createPageData(
	agent: AgentIdentity = support,
	overrides: Record<string, unknown> = {}
) {
	return {
		agent,
		configuration: configurationFor(agent),
		thread: createThread(),
		threadError: null,
		...overrides
	}
}

describe('AgentPage', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		mockGetAgentActivityFeed.mockResolvedValue(createActivityFeed())
		mockMergePastFeed.mockImplementation((current) => current)
	})

	afterEach(async () => {
		cleanup()
	})

	describe('Agent header', () => {
		it('renders the agent header for a user-created agent', async () => {
			render(AgentPageTestWrapper, { data: createPageData(support) })

			await expect.element(page.getByText('Support')).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: 'Subagents for Support' }))
				.toBeVisible()
		})

		it('renders the same tabs for every agent', async () => {
			render(AgentPageTestWrapper, { data: createPageData(analyst) })

			await expect
				.element(page.getByRole('tab', { name: /conversation/i }))
				.toBeVisible()
			await expect
				.element(page.getByRole('tab', { name: /activity/i }))
				.toBeVisible()
		})
	})

	describe('Conversation is the initial surface', () => {
		it('shows the empty conversation state', async () => {
			render(AgentPageTestWrapper, { data: createPageData() })

			await expect
				.element(page.getByText('No messages yet. Start a conversation!'))
				.toBeVisible()
		})

		it('renders stored thread items', async () => {
			render(AgentPageTestWrapper, {
				data: createPageData(support, {
					thread: createThread({
						items: [
							{
								id: 'm1',
								role: 'user',
								content: 'Hello there',
								createdAt: new Date().toISOString()
							}
						]
					})
				})
			})

			await expect.element(page.getByText('Hello there')).toBeVisible()
		})

		it('shows a thread error without failing the page', async () => {
			render(AgentPageTestWrapper, {
				data: createPageData(support, { threadError: 'Thread unavailable' })
			})

			await expect.element(page.getByText('Thread unavailable')).toBeVisible()
		})

		it('renders composer and model selector for a user-created agent', async () => {
			render(AgentPageTestWrapper, { data: createPageData() })

			await expect.element(page.getByText('Model:')).toBeVisible()
			await expect.element(page.getByRole('textbox')).toBeVisible()
		})

		it('does not render the former Ask Ava hand-off', async () => {
			render(AgentPageTestWrapper, { data: createPageData() })

			expect(page.getByRole('link', { name: /ask ava/i }).query()).toBeNull()
		})

		it('does not fetch activity before the tab is opened', async () => {
			render(AgentPageTestWrapper, { data: createPageData() })

			expect(mockGetAgentActivityFeed).not.toHaveBeenCalled()
		})
	})

	describe('Lazy activity feed', () => {
		it('loads and renders activity after opening the tab', async () => {
			mockGetAgentActivityFeed.mockResolvedValue(
				createActivityFeed({
					items: [createActivityItem({ action: 'Synced inbox' })]
				})
			)

			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()

			expect(mockGetAgentActivityFeed).toHaveBeenCalledWith('support')
			await expect.element(page.getByText('Synced inbox')).toBeVisible()
		})

		it('shows an empty state when the feed has no items', async () => {
			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()

			await expect.element(page.getByText('No activity yet.')).toBeVisible()
		})

		it('shows a load error from the feed', async () => {
			mockGetAgentActivityFeed.mockRejectedValue(
				new Error('Failed to load activity')
			)

			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()

			await expect
				.element(page.getByText('Failed to load activity'))
				.toBeVisible()
		})

		it('shows a load more button when the feed has more pages', async () => {
			mockGetAgentActivityFeed.mockResolvedValue(
				createActivityFeed({
					items: [createActivityItem()],
					nextCursor: 'cursor-abc'
				})
			)

			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()

			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.toBeVisible()
		})

		it('does not show load more when the feed is complete', async () => {
			mockGetAgentActivityFeed.mockResolvedValue(
				createActivityFeed({ items: [createActivityItem()] })
			)

			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()

			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.not.toBeInTheDocument()
		})

		it('fetches and merges an older page on load more', async () => {
			const older = createActivityFeed({
				items: [createActivityItem({ id: 'old', action: 'Older activity' })]
			})
			mockGetAgentActivityFeed
				.mockResolvedValueOnce(
					createActivityFeed({
						items: [createActivityItem({ id: 'new', action: 'Current' })],
						nextCursor: 'cursor-abc'
					})
				)
				.mockResolvedValueOnce(older)
			mockMergePastFeed.mockReturnValue(older)

			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()
			await page.getByRole('button', { name: /load more/i }).click()

			expect(mockGetAgentActivityFeed).toHaveBeenCalledWith(
				'support',
				20,
				'cursor-abc'
			)
			expect(mockMergePastFeed).toHaveBeenCalled()
			await expect.element(page.getByText('Older activity')).toBeVisible()
		})

		it('shows triggeredBy and status in activity cards', async () => {
			mockGetAgentActivityFeed.mockResolvedValue(
				createActivityFeed({
					items: [
						createActivityItem({
							action: 'Processed ticket',
							triggeredBy: 'heartbeat'
						})
					]
				})
			)

			render(AgentPageTestWrapper, { data: createPageData() })
			await page.getByRole('tab', { name: /activity/i }).click()

			await expect.element(page.getByText('Processed ticket')).toBeVisible()
			await expect.element(page.getByText(/heartbeat/)).toBeVisible()
			await expect.element(page.getByText('completed')).toBeVisible()
		})
	})

	describe('Agent switches', () => {
		it('returns to the conversation tab when the agent changes', async () => {
			const { rerender } = render(AgentPageTestWrapper, {
				data: createPageData(support)
			})
			await page.getByRole('tab', { name: /activity/i }).click()
			await expect
				.element(page.getByRole('tab', { name: /activity/i }))
				.toHaveAttribute('aria-selected', 'true')

			await rerender({
				data: createPageData(analyst)
			})

			await expect
				.element(page.getByRole('tab', { name: /conversation/i }))
				.toHaveAttribute('aria-selected', 'true')
		})

		it('drops an activity response that lands after the switch', async () => {
			let resolveOld: ((feed: ActivityFeed) => void) | undefined
			mockGetAgentActivityFeed.mockImplementationOnce(
				() =>
					new Promise<ActivityFeed>((resolve) => {
						resolveOld = resolve
					})
			)

			const { rerender } = render(AgentPageTestWrapper, {
				data: createPageData(support)
			})
			await page.getByRole('tab', { name: /activity/i }).click()

			// Switch while the first agent's feed is still pending.
			await rerender({ data: createPageData(analyst) })
			resolveOld?.(
				createActivityFeed({
					items: [createActivityItem({ action: 'Support-only event' })]
				})
			)

			// The new agent's Activity tab loads its own (empty) feed —
			// the late response never populates it.
			await page.getByRole('tab', { name: /activity/i }).click()
			await expect.element(page.getByText('No activity yet.')).toBeVisible()
			expect(page.getByText('Support-only event').query()).toBeNull()
		})

		it('restores each agent own stored model selection', async () => {
			localStorage.setItem(
				'ava.model.support',
				JSON.stringify({ id: 'stored-model', providerId: 'p1' })
			)
			try {
				const { rerender } = render(AgentPageTestWrapper, {
					data: createPageData(support)
				})
				// The stored selection is unknown to the (unloaded) catalog,
				// so the selector shows it as a picked-but-unknown model.
				await expect.element(page.getByText('Select model')).toBeVisible()

				await rerender({ data: createPageData(analyst) })

				// No stored selection for analyst: default routing, not the
				// other agent's key.
				await expect.element(page.getByText('Default')).toBeVisible()
			} finally {
				localStorage.removeItem('ava.model.support')
			}
		})
	})

	describe('running subagents', () => {
		it('shows the pill while a subagent runs and hides it when it ends', async () => {
			render(AgentPageTestWrapper, { data: createPageData(support) })
			const onEvent = capturedSockets.onEvent.at(-1)
			onEvent?.({
				type: 'subagent_task_started',
				data: {
					execution_id: 'exec-1',
					subagent_id: 'researcher',
					subagent_name: 'Researcher',
					initial_prompt: 'compare providers',
					model: 'child-model'
				}
			})
			await expect
				.element(page.getByRole('button', { name: '1 subagent' }))
				.toBeVisible()
			onEvent?.({
				type: 'subagent_task_ended',
				data: { execution_id: 'exec-1' }
			})
			await expect
				.element(page.getByRole('button', { name: '1 subagent' }))
				.not.toBeInTheDocument()
		})

		it('shows the Stop drawer after Stop while subagents run', async () => {
			render(AgentPageTestWrapper, { data: createPageData(support) })
			const onEvent = capturedSockets.onEvent.at(-1)
			capturedSockets.onState.at(-1)?.('live')
			onEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			onEvent?.({
				type: 'subagent_task_started',
				data: {
					execution_id: 'exec-1',
					subagent_id: 'researcher',
					subagent_name: 'Researcher',
					initial_prompt: 'compare providers',
					model: 'child-model'
				}
			})
			const stop = page.getByRole('button', { name: 'Stop', exact: true })
			await expect.element(stop).toBeVisible()
			await stop.click()
			await expect
				.element(page.getByText('Subagents still running: Researcher'))
				.toBeVisible()
			await expect
				.element(page.getByRole('button', { name: 'Stop them' }))
				.toBeVisible()
		})
	})
})
