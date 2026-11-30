import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { ActivityFeed, AgentActivityItem } from '#lib/services/agent'
import type { AgentIdentity } from '#lib/types/agent'
import TestWrapper from './TestWrapper.svelte'

vi.mock('#lib/services/agent', async (importOriginal) => ({
	...((await importOriginal()) as Record<string, unknown>),
	getAgentActivityFeed: vi.fn(),
	mergePastFeed: vi.fn(),
	getAgentThread: vi.fn()
}))

import { getAgentActivityFeed, mergePastFeed } from '#lib/services/agent'

const mockGetAgentActivityFeed = vi.mocked(getAgentActivityFeed)
const mockMergePastFeed = vi.mocked(mergePastFeed)

interface ThreadItem {
	id: string
	role: 'user' | 'assistant' | 'divider'
	content: string
}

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

function createTestActivityItem(
	overrides: Partial<AgentActivityItem> = {}
): AgentActivityItem {
	return {
		id: `activity-${Math.random()}`,
		createdAt: new Date().toISOString(),
		triggeredBy: 'cron',
		action: 'Test action',
		status: 'completed',
		...overrides
	}
}

function createTestFeed(
	items: AgentActivityItem[] = [],
	nextCursor: string | null = null
): ActivityFeed {
	return { items, nextCursor }
}

const mockMessages: ThreadItem[] = [
	{ id: '1', role: 'user', content: 'Hello' },
	{ id: '2', role: 'assistant', content: 'Hi there!' }
]

describe('AgentShell', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		mockGetAgentActivityFeed.mockResolvedValue(createTestFeed())
		mockMergePastFeed.mockImplementation((current) => current)
	})

	afterEach(async () => {
		cleanup()
	})

	describe('Header rendering', () => {
		it('renders the agent header with the provided agent', async () => {
			render(TestWrapper, { agent: superagent })

			await expect.element(page.getByText('Ava')).toBeVisible()
		})

		it('renders a separator', async () => {
			const { container } = render(TestWrapper, { agent: superagent })

			const separator = container.querySelector('[role="separator"]')
			expect(separator).toBeInTheDocument()
		})

		it('displays the agent name in the header', async () => {
			render(TestWrapper, { agent })

			await expect.element(page.getByText('Support')).toBeVisible()
		})
	})

	describe('Tab visibility', () => {
		it('shows tabs for every agent', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				onTabChange: vi.fn()
			})

			await expect
				.element(page.getByRole('tab', { name: 'Conversation' }))
				.toBeVisible()
			await expect
				.element(page.getByRole('tab', { name: 'Activity' }))
				.toBeVisible()
		})

		it('calls onTabChange when a tab is clicked', async () => {
			const onTabChange = vi.fn()

			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				onTabChange
			})

			await page.getByRole('tab', { name: 'Activity' }).click()

			expect(onTabChange).toHaveBeenCalledWith('activity')
		})

		it('marks the conversation tab selected on the conversation tab', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				onTabChange: vi.fn()
			})

			await expect
				.element(page.getByRole('tab', { name: 'Conversation' }))
				.toHaveAttribute('aria-selected', 'true')
		})

		it('marks the activity tab selected on the activity tab', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				onTabChange: vi.fn()
			})

			await expect
				.element(page.getByRole('tab', { name: 'Activity' }))
				.toHaveAttribute('aria-selected', 'true')
		})
	})

	describe('Conversation rendering', () => {
		it('renders thread items on the conversation tab for any agent', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadItems: mockMessages
			})

			await expect.element(page.getByText('Hello')).toBeVisible()
			await expect.element(page.getByText('Hi there!')).toBeVisible()
		})

		it('shows the empty state when the thread is empty', async () => {
			render(TestWrapper, {
				agent: superagent,
				activeTab: 'conversation',
				threadItems: []
			})

			await expect
				.element(page.getByText('No messages yet. Start a conversation!'))
				.toBeVisible()
		})

		it('hides the thread when the activity tab is selected', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				threadItems: mockMessages
			})

			expect(page.getByText('Hello').query()).toBeNull()
		})
	})

	describe('ActivityContent rendering', () => {
		it('renders activity items on the activity tab', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([
					createTestActivityItem({ action: 'Test activity' })
				])
			})

			await expect.element(page.getByText('Test activity')).toBeVisible()
		})

		it('shows the empty state when there is no activity', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([])
			})

			await expect.element(page.getByText('No activity yet.')).toBeVisible()
		})
	})

	describe('Children/footer slot', () => {
		it('renders the footer element', async () => {
			const { container } = render(TestWrapper, { agent })

			const footer = container.querySelector('footer')
			expect(footer).toBeInTheDocument()
		})

		it('keeps header and footer outside the scroll region', async () => {
			const { container } = render(TestWrapper, { agent })

			const shell = container.firstElementChild
			expect(shell).toHaveClass('h-full')

			const scrollRegion = container.querySelector('.flex-1.overflow-y-auto')
			expect(scrollRegion?.previousElementSibling?.tagName).toBe('HEADER')
			expect(scrollRegion?.nextElementSibling?.tagName).toBe('FOOTER')
		})
	})

	describe('Error states', () => {
		it('shows a thread error on the conversation tab', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadError: 'Failed to load thread'
			})

			await expect
				.element(page.getByText('Failed to load thread'))
				.toBeVisible()
		})

		it('hides thread content when there is a thread error', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadItems: mockMessages,
				threadError: 'Error occurred'
			})

			expect(page.getByText('Hello').query()).toBeNull()
			await expect.element(page.getByText('Error occurred')).toBeVisible()
		})

		it('shows an activity error on the activity tab', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityError: 'Failed to load activity'
			})

			await expect
				.element(page.getByText('Failed to load activity'))
				.toBeVisible()
		})

		it('hides activity content when there is an activity error', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([
					createTestActivityItem({ action: 'Test' })
				]),
				activityError: 'Error loading'
			})

			expect(page.getByText('Test').query()).toBeNull()
		})
	})

	describe('Loading states', () => {
		it('shows loading on the activity tab', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				isLoadingActivity: true
			})

			await expect.element(page.getByText('Loading...')).toBeVisible()
		})

		it('prioritizes the activity error over loading', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				isLoadingActivity: true,
				activityError: 'Activity error'
			})

			await expect.element(page.getByText('Activity error')).toBeVisible()
			expect(page.getByText('Loading...').query()).toBeNull()
		})
	})

	describe('Conversation load more', () => {
		it('renders load more when the thread has more pages', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadItems: mockMessages,
				threadNextCursor: 'next-page-token',
				onThreadLoadMore: vi.fn()
			})

			await expect
				.element(page.getByRole('button', { name: 'Load more' }))
				.toBeVisible()
		})

		it('calls onThreadLoadMore when clicked', async () => {
			const onThreadLoadMore = vi.fn()

			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadItems: mockMessages,
				threadNextCursor: 'next-page-token',
				onThreadLoadMore
			})

			await page.getByRole('button', { name: 'Load more' }).click()

			expect(onThreadLoadMore).toHaveBeenCalled()
		})

		it('shows the load-more error with the retry message', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadItems: mockMessages,
				threadNextCursor: 'next-cursor',
				threadLoadMoreError: 'Failed to load more',
				onThreadLoadMore: vi.fn()
			})

			await expect
				.element(page.getByText('Failed to load more. Try again.'))
				.toBeVisible()
		})

		it('disables load more while loading', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'conversation',
				threadItems: mockMessages,
				threadNextCursor: 'next-cursor',
				threadIsLoadingMore: true,
				onThreadLoadMore: vi.fn()
			})

			const button = page.getByRole('button', { name: 'Loading...' })
			await expect.element(button).toBeVisible()
			await expect.element(button).toBeDisabled()
		})
	})

	describe('Activity load more', () => {
		it('renders load more when the feed has a cursor', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([createTestActivityItem()], 'next-cursor')
			})

			await expect
				.element(page.getByRole('button', { name: 'Load more' }))
				.toBeVisible()
		})

		it('fetches the older page and hands back the merged feed', async () => {
			const onActivityLoadMore = vi.fn()
			const olderItems = [createTestActivityItem({ action: 'Older activity' })]
			const olderFeed = createTestFeed(olderItems, null)
			mockGetAgentActivityFeed.mockResolvedValue(olderFeed)
			const mergedFeed = createTestFeed(
				[...olderItems, createTestActivityItem({ action: 'Current' })],
				null
			)
			mockMergePastFeed.mockReturnValue(mergedFeed)

			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed(
					[createTestActivityItem({ action: 'Current' })],
					'next-cursor'
				),
				onActivityLoadMore
			})

			await page.getByRole('button', { name: 'Load more' }).click()

			expect(mockGetAgentActivityFeed).toHaveBeenCalledWith(
				'support',
				20,
				'next-cursor'
			)
			expect(mockMergePastFeed).toHaveBeenCalled()
			expect(onActivityLoadMore).toHaveBeenCalledWith(mergedFeed)
		})

		it('shows a load-more error when the fetch fails', async () => {
			mockGetAgentActivityFeed.mockRejectedValue(new Error('Network failure'))

			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([createTestActivityItem()], 'next-cursor')
			})

			await page.getByRole('button', { name: 'Load more' }).click()

			await expect
				.element(page.getByText('Network failure. Try again.'))
				.toBeVisible()
		})

		it('does not fetch when there is no cursor', async () => {
			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([createTestActivityItem()])
			})

			expect(mockGetAgentActivityFeed).not.toHaveBeenCalled()
		})

		it('retries the next page after a failure', async () => {
			const onActivityLoadMore = vi.fn()
			mockGetAgentActivityFeed
				.mockRejectedValueOnce(new Error('Failed'))
				.mockResolvedValueOnce(createTestFeed())

			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([createTestActivityItem()], 'next-cursor'),
				onActivityLoadMore
			})

			await page.getByRole('button', { name: 'Load more' }).click()
			await expect.element(page.getByText('Failed. Try again.')).toBeVisible()
			await page.getByRole('button', { name: 'Load more' }).click()

			expect(mockGetAgentActivityFeed).toHaveBeenCalledTimes(2)
		})

		it('falls back to the generic message for a non-Error rejection', async () => {
			mockGetAgentActivityFeed.mockRejectedValue('string error')

			render(TestWrapper, {
				agent,
				activeTab: 'activity',
				activityFeed: createTestFeed([createTestActivityItem()], 'next-cursor')
			})

			await page.getByRole('button', { name: 'Load more' }).click()

			await expect.element(page.getByText('Failed to load more')).toBeVisible()
		})
	})
})
