import { tick } from 'svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { page, userEvent } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type {
	AgentSocketEvent,
	AgentSocketState,
	AgentThread,
	LifecycleEvent,
	QueueOperation
} from '#lib/services/agent'
import {
	type AgentConfigWithIdentity,
	SUPERAGENT_AGENT
} from '#lib/types/agent'
import type { QueueItem } from '#lib/types/gen/wstypes.gen'
import AgentPageTestWrapper from './AgentPageTestWrapper.svelte'

vi.mock('#lib/services/api', () => ({
	api: {
		// The shared model catalog the selector's store loads once.
		get: vi.fn((url: string) => ({
			json: async () => {
				if (url === 'models') {
					return {
						groups: [
							{
								providerName: 'OpenAI',
								models: [
									{ id: 'gpt-4o', providerId: 'p-1' },
									{ id: 'gpt-4o-mini', providerId: 'p-1' }
								]
							},
							{
								providerName: 'Queue',
								models: [{ id: 'm1', providerId: 'p1' }]
							}
						]
					}
				}
				return {}
			}
		}))
	}
}))
const acceptedOp = { accepted: true, itemId: 'q-test' }
const socketMock = {
	sendPrompt: vi.fn((content: string) => {
		// The claim hides the item from the queue and the start commits
		// the user row into the thread: the page's echo hangs off that
		// lifecycle event, exactly as the server orders them.
		capturedOnEvent?.({
			type: 'queue_state',
			data: { items: [], held: false }
		})
		sendLifecycle({
			kind: 'item_started',
			itemId: 'q-test',
			threadId: 'thread-1',
			userMessageId: 'stored-u',
			rows: [row('stored-u', 'user', content)]
		})
		return Promise.resolve(acceptedOp)
	}),
	sendNow: vi.fn((_itemId: string) => Promise.resolve(acceptedOp)),
	editBegin: vi.fn((_itemId: string) => Promise.resolve(acceptedOp)),
	editUpdate: vi.fn(
		(
			_itemId: string,
			_content: string,
			_selection: unknown
		): Promise<QueueOperation> => Promise.resolve(acceptedOp)
	),
	sendInterrupt: vi.fn(),
	close: vi.fn()
}
/** Makes the next edit_begin acknowledgement follow its paused snapshot,
 * as the gateway orders them on the connection. */
function respondWithPaused(item: QueueItem) {
	socketMock.editBegin.mockImplementationOnce(() => {
		capturedOnEvent?.({
			type: 'queue_state',
			data: {
				items: [{ ...item, status: 'paused', pause_reason: 'editing' }],
				held: false
			}
		})
		return Promise.resolve(acceptedOp)
	})
}
let capturedOnEvent: ((event: AgentSocketEvent) => void) | undefined
let capturedOnState: ((state: AgentSocketState) => void) | undefined

vi.mock('#lib/services/agent/ws', () => ({
	createAgentSocket: vi.fn(
		(
			_agentId: string,
			onEvent: (event: unknown) => void,
			onState?: (state: unknown) => void
		) => {
			capturedOnEvent = onEvent as typeof capturedOnEvent
			capturedOnState = onState as typeof capturedOnState
			// The fake lane skips the handshake's wire traffic but not
			// its result: the surface is live from the start, so the
			// composer's readiness gate opens exactly as it does after
			// a real sync_ready.
			onState?.('live')
			return socketMock
		}
	)
}))

import { type ApiResponsePromise, api } from '#lib/services/api'

/** One display row as the lifecycle wire carries it. */
function row(
	id: string,
	role: 'user' | 'assistant' | 'tool' | 'error',
	content: string
) {
	return { id, role, content, createdAt: '2026-11-21T00:00:00.000Z' }
}

/** One committed call-anchored tool row. */
function toolRow(
	id: string,
	runId: string,
	callId: string,
	name: string,
	args: string,
	result = ''
) {
	return {
		id,
		runId,
		role: 'tool' as const,
		content: '',
		createdAt: '2026-11-21T00:00:00.000Z',
		tool: { callId, name, args, result }
	}
}

let lifecyclePos = 0

/** Delivers one committed lifecycle batch: the events arrive inside a
 * single frame, the cursor advancing past them. */
function sendLifecycle(...events: Partial<LifecycleEvent>[]) {
	lifecyclePos += events.length
	capturedOnEvent?.({
		type: 'lifecycle',
		data: {
			cursor: `v1:test:${lifecyclePos}`,
			events: events.map((event, index) => ({
				pos: lifecyclePos - events.length + index + 1,
				batchEnd: index === events.length - 1,
				...event
			}))
		}
	})
}

/** A committed run's terminal event: the rows ride the event, so the
 * display never refetches to learn them. */
function itemFinished(
	itemId: string,
	rows: Array<ReturnType<typeof row>>,
	overrides: Partial<LifecycleEvent> = {}
) {
	return {
		kind: 'item_finished',
		itemId,
		outcome: 'completed',
		threadId: 'thread-1',
		rows,
		...overrides
	}
}

/** A committed thread switch with its display divider. */
function threadChanged(to: string, from: string) {
	return {
		kind: 'thread_changed',
		itemId: `cmd-${to}`,
		threadId: to,
		previousThreadId: from,
		divider: {
			id: to,
			role: 'divider' as const,
			content: 'New session',
			createdAt: '2026-11-21T00:00:00.000Z'
		}
	}
}

/** One streamed piece of the active run's answer. */
function sendChunk(id: string, delta: string, seq: number) {
	capturedOnEvent?.({
		type: 'message_chunk',
		data: { id, delta, seq }
	})
}

/** Ends the handshake: the runtime hand-off replaces the queue
 * projection and the live tail, and the socket goes live. */
function sendSyncReady(
	queue: { items?: QueueItem[]; held?: boolean } = {},
	prefix?: {
		item_id: string
		user_message_id?: string
		content?: string
		text: string
		last_seq: number
	},
	lane?: {
		active: boolean
		working: boolean
		compacting: boolean
		reasoning: boolean
		model: string
	}
) {
	lifecyclePos += 1
	capturedOnEvent?.({
		type: 'sync_ready',
		data: {
			cursor: `v1:test:${lifecyclePos}`,
			queue: {
				items: queue.items ?? [],
				held: queue.held ?? false
			},
			lane: lane ?? {
				active: false,
				working: false,
				compacting: false,
				reasoning: false,
				model: ''
			},
			prefix
		}
	})
	capturedOnState?.('live')
}

function createThread(
	items: Array<{
		id: string
		role: 'user' | 'assistant' | 'divider'
		content: string
	}>,
	opts: { nextCursor?: string | null; threadId?: string } = {}
): AgentThread {
	return {
		items: items.map((item, index) => ({
			id: item.id,
			role: item.role,
			content: item.content,
			// The wire order: the first item is the oldest.
			createdAt: new Date(
				Date.now() - (items.length - 1 - index) * 60_000
			).toISOString()
		})),
		nextCursor: opts.nextCursor ?? null,
		threadId: opts.threadId ?? 'thread-1'
	}
}

function createActivityFeed(
	items: Array<{
		id: string
		action: string
		status?: 'running' | 'completed' | 'failed'
		triggeredBy?: string
		message?: string
	}>,
	opts: { nextCursor?: string | null } = {}
) {
	return {
		items: items.map((item, index) => ({
			id: item.id,
			createdAt: new Date(Date.now() - index * 60_000).toISOString(),
			action: item.action,
			status: item.status ?? 'completed',
			triggeredBy: item.triggeredBy ?? 'cron',
			message: item.message
		})),
		nextCursor: opts.nextCursor ?? null
	}
}

/** The transcript's top-level rows, in display order. */
function rowTexts(container: HTMLElement): string[] {
	return Array.from(
		container.querySelectorAll('div.flex.flex-col.gap-4 > *')
	).map((el) => (el.textContent ?? '').trim())
}

const superagentConfiguration: AgentConfigWithIdentity = {
	...SUPERAGENT_AGENT,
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

function createMockData(overrides: Record<string, unknown> = {}) {
	return {
		agent: SUPERAGENT_AGENT,
		configuration: superagentConfiguration,
		thread: null,
		threadError: null,
		...overrides
	}
}

describe('AgentPage (superagent branch)', () => {
	afterEach(async () => {
		cleanup()
		vi.clearAllMocks()
		localStorage.clear()
	})

	describe('initial rendering', () => {
		it('renders agent header with superagent name', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			await expect.element(page.getByText('Ava')).toBeVisible()
		})

		it('renders model selector', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			// role=combobox is nameFrom:author — its accessible name is empty, so
			// match the visible label via text content instead
			const modelButton = page.getByRole('combobox')
			await expect.element(modelButton).toBeVisible()
			await expect
				.element(modelButton)
				.toHaveTextContent(/Default|GPT|Claude|Gemini|Grok/i)
		})

		it('renders text area', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toBeVisible()
		})

		it('uses a breakout footer with a centered composer and right-aligned model selector', async () => {
			const { container } = render(AgentPageTestWrapper, {
				data: createMockData()
			})
			const footer = container.querySelector('footer')
			expect(footer).toBeInTheDocument()
			expect(footer?.className).not.toContain('content-container')

			// The composer column: full-width wrapper capping at the
			// content max width, selector row stacked above it.
			const composerColumn = footer?.querySelector(
				'.mx-auto.w-full.md\\:max-w-\\[calc\\(var\\(--content-max-width\\)\\+2rem\\)\\]'
			)
			expect(composerColumn).toBeInTheDocument()

			const modelSelectorRow = composerColumn?.querySelector(
				'.mr-3\\.25.flex.items-center.justify-end'
			)
			expect(modelSelectorRow).toBeInTheDocument()
		})
	})

	describe('thread messages from page data', () => {
		it('renders thread messages from page data', async () => {
			const threadPage = createThread([
				{ id: '1', role: 'assistant', content: 'Welcome back' },
				{ id: '2', role: 'user', content: 'Show me updates' }
			])

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect.element(page.getByText('Welcome back')).toBeVisible()
			await expect.element(page.getByText('Show me updates')).toBeVisible()
		})

		it('renders user messages with right alignment', async () => {
			const threadPage = createThread([
				{ id: '1', role: 'user', content: 'User message here' }
			])

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			const message = page.getByText('User message here')
			await expect.element(message).toBeVisible()
		})

		it('renders assistant messages with left alignment', async () => {
			const threadPage = createThread([
				{ id: '1', role: 'assistant', content: 'Assistant reply here' }
			])

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			const message = page.getByText('Assistant reply here')
			await expect.element(message).toBeVisible()
		})

		it('shows no messages placeholder when thread is empty', async () => {
			const threadPage = createThread([])

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect.element(page.getByText(/no messages yet/i)).toBeVisible()
		})
	})

	describe('load more functionality', () => {
		it('shows load more button above thread list when nextCursor exists', async () => {
			const threadPage = createThread(
				[
					{ id: '1', role: 'user', content: 'Oldest message' },
					{ id: '2', role: 'assistant', content: 'Middle message' },
					{ id: '3', role: 'user', content: 'Latest message' }
				],
				{ nextCursor: 'cursor-abc' }
			)

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			const loadMoreButton = page.getByRole('button', { name: /load more/i })
			await expect.element(loadMoreButton).toBeVisible()
		})

		it('hides load more button when nextCursor is null', async () => {
			const threadPage = createThread([
				{ id: '1', role: 'user', content: 'Only message' }
			])

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.not.toBeInTheDocument()
		})
	})

	describe('error handling', () => {
		it('shows inline error state when initial thread load fails', async () => {
			render(AgentPageTestWrapper, {
				data: createMockData({
					thread: null,
					threadError: 'Failed to load conversation'
				})
			})

			await expect
				.element(page.getByText(/failed to load conversation/i))
				.toBeVisible()
		})

		it('keeps page shell visible when thread load fails', async () => {
			render(AgentPageTestWrapper, {
				data: createMockData({
					thread: null,
					threadError: 'Failed to load conversation'
				})
			})

			await expect.element(page.getByText('Ava')).toBeVisible()
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toBeVisible()
		})
	})

	describe('load more failure handling', () => {
		it('preserves existing messages when load more fails', async () => {
			vi.mocked(api.get).mockReturnValue({
				json: async () => Promise.reject(new Error('Network error'))
			} as ApiResponsePromise)

			const threadPage = createThread(
				[{ id: '1', role: 'user', content: 'Existing message' }],
				{
					nextCursor: 'cursor-abc'
				}
			)

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect.element(page.getByText('Existing message')).toBeVisible()

			const loadMoreButton = page.getByRole('button', { name: /load more/i })
			await loadMoreButton.click()

			await expect.element(page.getByText('Existing message')).toBeVisible()
		})

		it('shows retry affordance when load more fails', async () => {
			vi.mocked(api.get).mockReturnValue({
				json: async () => Promise.reject(new Error('Network error'))
			} as ApiResponsePromise)

			const threadPage = createThread(
				[{ id: '1', role: 'user', content: 'Existing message' }],
				{
					nextCursor: 'cursor-abc'
				}
			)

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			const loadMoreButton = page.getByRole('button', { name: /load more/i })
			await loadMoreButton.click()

			await expect.element(page.getByText(/network error/i)).toBeVisible()
			await expect.element(page.getByText(/try again/i)).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.toBeVisible()
		})
	})

	describe('pagination merge order', () => {
		it('prepends older items above current items', async () => {
			const olderPage = createThread(
				[
					{ id: '1', role: 'user', content: 'Oldest message' },
					{ id: '2', role: 'assistant', content: 'Old reply' }
				],
				{ nextCursor: null }
			)

			vi.mocked(api.get).mockReturnValue({
				json: async () => olderPage
			} as ApiResponsePromise)

			const threadPage = createThread(
				[
					{ id: '3', role: 'user', content: 'Newer message' },
					{ id: '4', role: 'assistant', content: 'Newest reply' }
				],
				{ nextCursor: 'cursor-abc' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect.element(page.getByText('Newer message')).toBeVisible()

			const loadMoreButton = page.getByRole('button', { name: /load more/i })
			await loadMoreButton.click()

			await expect.element(page.getByText('Oldest message')).toBeVisible()
			// The merged thread still reads oldest→newest, top to bottom.
			await vi.waitFor(() => {
				const texts = Array.from(
					container.querySelectorAll('div.flex.flex-col.gap-4 > *')
				).map((el) => (el.textContent ?? '').trim())
				expect(texts).toEqual([
					'Oldest message',
					'Old reply',
					'Newer message',
					'Newest reply'
				])
			})
		})

		it('keeps the displayed copy when a load-more page repeats it', async () => {
			// A thread already on screen must keep its own row: the
			// incoming page's copy of the same key never renders.
			const olderPage = createThread(
				[
					{ id: '2', role: 'user', content: 'Oldest message' },
					{ id: '3', role: 'user', content: 'server copy of the newer row' }
				],
				{ nextCursor: null }
			)

			vi.mocked(api.get).mockReturnValue({
				json: async () => olderPage
			} as ApiResponsePromise)

			const threadPage = createThread(
				[{ id: '3', role: 'user', content: 'Newer message' }],
				{ nextCursor: 'thread-1:3' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect.element(page.getByText('Newer message')).toBeVisible()

			await page.getByRole('button', { name: /load more/i }).click()

			await vi.waitFor(() => {
				const texts = Array.from(
					container.querySelectorAll('div.flex.flex-col.gap-4 > *')
				).map((el) => (el.textContent ?? '').trim())
				expect(texts).toEqual(['Oldest message', 'Newer message'])
			})
			await expect
				.element(page.getByText('server copy of the newer row'))
				.not.toBeInTheDocument()
		})
	})

	describe('tab switching', () => {
		it('shows conversation tab and activity tab', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			await expect
				.element(page.getByRole('tab', { name: /conversation/i }))
				.toBeVisible()
			await expect
				.element(page.getByRole('tab', { name: /activity/i }))
				.toBeVisible()
		})

		it('defaults to conversation tab selected', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			const conversationTab = page.getByRole('tab', { name: /conversation/i })
			await expect
				.element(conversationTab)
				.toHaveAttribute('aria-selected', 'true')
		})

		it('switches to the activity tab and keeps the composer visible', async () => {
			const activityPage = createActivityFeed([
				{ id: 'a1', action: 'Searched web', status: 'completed' }
			])
			vi.mocked(api.get).mockReturnValue({
				json: async () => activityPage
			} as ApiResponsePromise)

			render(AgentPageTestWrapper, { data: createMockData() })

			const activityTab = page.getByRole('tab', { name: /activity/i })
			await activityTab.click()

			await expect.element(activityTab).toHaveAttribute('aria-selected', 'true')

			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toBeVisible()
		})

		it('lazy-loads activity on first tab open and preserves conversation state', async () => {
			const activityPage = createActivityFeed([
				{ id: 'a1', action: 'Searched web', status: 'completed' }
			])
			vi.mocked(api.get).mockReturnValue({
				json: async () => activityPage
			} as ApiResponsePromise)

			const threadPage = createThread([
				{ id: '1', role: 'user', content: 'My message' }
			])

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})

			await expect.element(page.getByText('My message')).toBeVisible()

			const activityTab = page.getByRole('tab', { name: /activity/i })
			await activityTab.click()

			await expect.element(page.getByText('Searched web')).toBeVisible()
			await expect.element(page.getByText('completed')).toBeVisible()

			const conversationTab = page.getByRole('tab', { name: /conversation/i })
			await conversationTab.click()

			await expect.element(page.getByText('My message')).toBeVisible()
		})

		it('shows activity error when lazy load fails', async () => {
			vi.mocked(api.get).mockReturnValue({
				json: async () => Promise.reject(new Error('Activity load failed'))
			} as ApiResponsePromise)

			render(AgentPageTestWrapper, { data: createMockData() })

			const activityTab = page.getByRole('tab', { name: /activity/i })
			await activityTab.click()

			await expect
				.element(page.getByText(/activity load failed/i))
				.toBeVisible()

			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toBeVisible()
		})

		it('renders activity cards with triggeredBy and status', async () => {
			const activityPage = createActivityFeed([
				{
					id: 'a1',
					action: 'Ran analysis',
					status: 'completed',
					triggeredBy: 'alice@example.com'
				}
			])
			vi.mocked(api.get).mockReset()
			vi.mocked(api.get).mockReturnValue({
				json: async () => activityPage
			} as ApiResponsePromise)

			render(AgentPageTestWrapper, { data: createMockData() })

			const activityTab = page.getByRole('tab', { name: /activity/i })
			await activityTab.click()

			await expect.element(page.getByText(/alice@example.com/)).toBeVisible()
			await expect.element(page.getByText('completed')).toBeVisible()
			await expect.element(page.getByText('Ran analysis')).toBeVisible()
		})

		it('renders activity cards with message when present', async () => {
			const activityPage = createActivityFeed([
				{
					id: 'a1',
					action: 'Processed data',
					status: 'failed',
					triggeredBy: 'bob@example.com',
					message: 'Connection refused'
				}
			])
			vi.mocked(api.get).mockReturnValue({
				json: async () => activityPage
			} as ApiResponsePromise)

			render(AgentPageTestWrapper, { data: createMockData() })

			const activityTab = page.getByRole('tab', { name: /activity/i })
			await activityTab.click()

			await expect.element(page.getByText('Processed data')).toBeVisible()
			await expect.element(page.getByText('Connection refused')).toBeVisible()
		})
	})

	describe('composer submit over websocket', () => {
		it('sends the prompt on submit; going live asks the gateway for nothing', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'hello over ws{Enter}')

			await vi.waitFor(() => {
				expect(socketMock.sendPrompt).toHaveBeenCalledWith(
					'hello over ws',
					null,
					expect.any(String)
				)
			})
			// The lane needs no resync request anymore: readiness is the
			// sync hand-off itself, so going live only renders.
			capturedOnState?.('live')
			await expect.element(page.getByText('connected')).toBeVisible()
		})

		it('renders live state from the socket state callback', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'connect me{Enter}')

			capturedOnState?.('live')

			await expect.element(page.getByText('connected')).toBeVisible()
		})

		it('renders reconnecting state and drops the stale lane', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'status please{Enter}')

			capturedOnState?.('live')
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: false,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await expect
				.element(page.getByText(/lane active · Default · queue 0/))
				.toBeVisible()

			capturedOnState?.('reconnecting')
			await expect.element(page.getByText('reconnecting…')).toBeVisible()
			await vi.waitFor(() => {
				expect(page.getByText(/lane active/).elements()).toHaveLength(0)
			})
		})

		it('renders lane status from the lane_status event', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'status please{Enter}')

			capturedOnState?.('live')
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: false,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})

			await expect
				.element(page.getByText(/lane active · Default · queue 0/))
				.toBeVisible()
		})

		it('counts waiting queue entries in the lane strip', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'status please{Enter}')

			capturedOnState?.('live')
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})

			// Waiting rows are every queued or paused entry in the snapshot.
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'first waiting',
							kind: 'prompt',
							status: 'queued'
						},
						{
							id: 'q-2',
							content: 'second waiting',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText(/queue 2/)).toBeVisible()

			// A stale lane_status count never lowers the projection.
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await expect.element(page.getByText(/queue 2/)).toBeVisible()

			// The claim empties the queue and the count follows.
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			await expect.element(page.getByText(/queue 0/)).toBeVisible()
		})

		it('echoes the prompt and streams the answer into the tail', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'stream me{Enter}')

			await expect.element(page.getByText('stream me')).toBeVisible()

			sendChunk('q-test', 'hello ', 1)
			sendChunk('q-test', 'streamed', 2)
			await expect.element(page.getByText('hello streamed')).toBeVisible()

			// The run commits: its rows ride the terminal event, and the
			// streamed copy gives way to the committed one.
			sendLifecycle(
				itemFinished('q-test', [
					row('stored-u', 'user', 'stream me'),
					row('stored-a', 'assistant', 'hello streamed world')
				])
			)
			await vi.waitFor(() => {
				expect(page.getByText('stream me').elements()).toHaveLength(1)
				expect(page.getByText('hello streamed world').elements()).toHaveLength(
					1
				)
			})
		})

		it('shows the thinking marker only while the lane reports reasoning', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'think hard{Enter}')
			await expect.element(page.getByText('think hard')).toBeVisible()

			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: true,
					model: ''
				}
			})
			await expect.element(page.getByText('Thinking')).toBeVisible()

			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await vi.waitFor(() => {
				expect(page.getByText('Thinking').elements()).toHaveLength(0)
			})
		})

		it('places the committed rows when a run settles — no refetch', async () => {
			const { container } = render(AgentPageTestWrapper, {
				data: createMockData()
			})
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'recon me{Enter}')
			await expect.element(page.getByText('recon me')).toBeVisible()

			sendChunk('q-test', 'stored ', 1)

			// The terminal event carries the persisted run: the rows
			// ride it, so the display never refetches.
			sendLifecycle(
				itemFinished('q-test', [
					row('stored-u', 'user', 'recon me'),
					row('stored-a', 'assistant', 'stored answer')
				])
			)

			const urls = vi.mocked(api.get).mock.calls.map(([url]) => String(url))
			expect(urls.filter((url) => url.includes('thread?'))).toEqual([])
			// The stored rows render the run; the live copies are gone —
			// nothing appears twice — and the settled run sits at the
			// bottom, still oldest→newest.
			await vi.waitFor(() => {
				expect(page.getByText('recon me').elements()).toHaveLength(1)
				expect(page.getByText('stored answer').elements()).toHaveLength(1)
			})
			const texts = Array.from(
				container.querySelectorAll('div.flex.flex-col.gap-4 > *')
			).map((el) => (el.textContent ?? '').trim())
			const promptIdx = texts.findIndex((t) => t.includes('recon me'))
			const answerIdx = texts.findIndex((t) => t.includes('stored answer'))
			expect(answerIdx).toBeGreaterThan(promptIdx)
		})

		it('settles a tool run: committed turns ride their own events', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'search otters{Enter}')

			// The model's call group commits first: its call-anchored
			// tool item starts with an empty result.
			sendLifecycle({
				kind: 'message_committed',
				itemId: 'q-test',
				threadId: 'thread-1',
				rows: [
					row('stored-a1', 'assistant', ''),
					toolRow(
						'stored-t',
						'q-test',
						'call-1',
						'web_search',
						'{"query":"otters"}'
					)
				]
			})
			// The invocation marks the committed call item pending.
			sendLifecycle({
				kind: 'tool_started',
				itemId: 'q-test',
				threadId: 'thread-1',
				invocationId: 'inv-1',
				callId: 'call-1',
				toolName: 'web_search',
				toolArgs: '{"query":"otters"}'
			})
			// The gateway shape: tool_finished carries the same call item
			// with its result filled, updating it in place.
			sendLifecycle({
				kind: 'tool_finished',
				itemId: 'q-test',
				invocationId: 'inv-1',
				callId: 'call-1',
				threadId: 'thread-1',
				toolResult: '"2 hits"',
				rows: [
					toolRow(
						'stored-t',
						'q-test',
						'call-1',
						'web_search',
						'{"query":"otters"}',
						'"2 hits"'
					)
				]
			})
			await vi.waitFor(() => {
				expect(page.getByText(/web_search/).elements()).toHaveLength(1)
			})

			// A mid-run assistant turn commits before the terminal one:
			// its row rides message_committed and must survive
			// settlement without reload or duplication.
			sendLifecycle({
				kind: 'message_committed',
				itemId: 'q-test',
				threadId: 'thread-1',
				rows: [row('stored-r1', 'assistant', 'turn one text')]
			})
			await vi.waitFor(() => {
				expect(page.getByText('turn one text').elements()).toHaveLength(1)
			})

			// The terminal event carries only the terminal rows; the
			// committed tool and mid-run rows are already placed.
			sendLifecycle(
				itemFinished('q-test', [
					row('stored-u', 'user', 'search otters'),
					row('stored-a', 'assistant', 'found 2 hits')
				])
			)
			await vi.waitFor(() => {
				expect(page.getByText(/web_search/).elements()).toHaveLength(1)
				expect(page.getByText('turn one text').elements()).toHaveLength(1)
				expect(page.getByText('found 2 hits').elements()).toHaveLength(1)
			})
		})

		it('settles a stored failure into one durable error row', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'fail me{Enter}')

			// The failure commits durably: its row rides the terminal
			// event instead of a transient wire error.
			sendLifecycle(
				itemFinished(
					'q-test',
					[
						row('stored-u', 'user', 'fail me'),
						row(
							'stored-e',
							'error',
							'no default model set — pick a model in the composer'
						)
					],
					{ outcome: 'failed' }
				)
			)

			// Prompt and failure each render exactly once.
			await vi.waitFor(() => {
				expect(
					page
						.getByText('no default model set — pick a model in the composer')
						.elements()
				).toHaveLength(1)
				expect(page.getByText('fail me').elements()).toHaveLength(1)
			})
		})

		it('keeps a transient error bubble through a later run’s settlement', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'fail me{Enter}')

			// The journal write failed: the failure surfaces as a
			// transient bubble only — no durable row exists for a later
			// settle to carry or retire.
			capturedOnEvent?.({
				type: 'error',
				data: {
					run_id: 'q-test',
					message: 'read provider p-1: no rows'
				}
			})
			await expect
				.element(page.getByText('read provider p-1: no rows'))
				.toBeVisible()

			// A later run settles from its event; the uncovered bubble
			// stays visible alongside the new answer.
			sendLifecycle(
				itemFinished('run-2', [row('stored-a', 'assistant', 'later answer')])
			)
			await vi.waitFor(() => {
				expect(page.getByText('later answer').elements()).toHaveLength(1)
			})
			await expect
				.element(page.getByText('read provider p-1: no rows'))
				.toBeVisible()
		})

		it('renders repeated identical failures as distinct rows', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'fail me{Enter}')

			// Two runs fail with the same message: each commits its own
			// row under its own id.
			sendLifecycle(
				itemFinished(
					'run-1',
					[row('u-1', 'user', 'fail me'), row('e-1', 'error', 'same failure')],
					{ outcome: 'failed' }
				),
				itemFinished(
					'run-2',
					[row('u-2', 'user', 'fail me'), row('e-2', 'error', 'same failure')],
					{ outcome: 'failed' }
				)
			)

			await vi.waitFor(() => {
				expect(page.getByText('same failure').elements()).toHaveLength(2)
			})
		})

		it('keeps following the stream as chunks grow the answer', async () => {
			const scrollTo = vi.spyOn(HTMLElement.prototype, 'scrollTo')
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'follow me{Enter}')

			sendChunk('q-test', 'first', 1)
			await expect.element(page.getByText('first')).toBeVisible()

			// A chunk that grows the existing bubble must scroll again —
			// the follow cannot depend on the message count alone.
			scrollTo.mockClear()
			sendChunk('q-test', ' second', 2)
			await expect.element(page.getByText('first second')).toBeVisible()
			await vi.waitFor(() => {
				expect(scrollTo).toHaveBeenCalled()
			})
			scrollTo.mockRestore()
		})

		it('renders the stop control while the lane works and sends interrupt on click', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'long run{Enter}')

			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})

			const stop = page.getByRole('button', { name: 'Stop' })
			await expect.element(stop).toBeVisible()
			await stop.click()
			await vi.waitFor(() => {
				expect(socketMock.sendInterrupt).toHaveBeenCalledTimes(1)
			})
		})

		it('hides Stop and returns Send when lane_status.working clears alone', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'long run{Enter}')

			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await expect
				.element(page.getByRole('button', { name: 'Stop' }))
				.toBeVisible()

			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: false,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await expect
				.element(page.getByRole('button', { name: 'Stop' }))
				.not.toBeInTheDocument()
			await expect
				.element(page.getByPlaceholder('Enter your query!'))
				.toBeVisible()
		})
	})

	describe('queue surface', () => {
		it('renders pending items from snapshots, oldest first', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'first waiting',
							kind: 'prompt',
							status: 'queued'
						},
						{
							id: 'q-2',
							content: 'second waiting',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})

			await expect.element(page.getByText('first waiting')).toBeVisible()
			await expect.element(page.getByText('second waiting')).toBeVisible()

			// The strip's queue count follows snapshots, not just
			// lane_status broadcasts.
			capturedOnState?.('live')
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: false,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await expect.element(page.getByText(/queue 2/)).toBeVisible()
		})

		it('targets the clicked item with send_now', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'first waiting',
							kind: 'prompt',
							status: 'queued'
						},
						{
							id: 'q-2',
							content: 'second waiting',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})

			await page
				.getByRole('button', { name: /send now/i })
				.nth(1)
				.click()

			await vi.waitFor(() => {
				expect(socketMock.sendNow).toHaveBeenCalledWith('q-2')
			})
		})

		it('replaces a repeated pre-start failure bubble after editing the paused entry', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const paused: QueueItem = {
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'paused',
				pause_reason: 'model failed',
				model: null
			}
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [paused], held: false }
			})
			capturedOnEvent?.({
				type: 'error',
				data: { run_id: 'q-1', message: 'model unavailable' }
			})
			await expect.element(page.getByText('model unavailable')).toBeVisible()

			respondWithPaused(paused)
			await page.getByRole('button', { name: 'Edit and resend' }).click()
			await vi.waitFor(() => {
				expect(socketMock.editBegin).toHaveBeenCalledWith('q-1')
			})
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')
			await textarea.fill('edited text')
			await userEvent.type(textarea, '{Enter}')
			await vi.waitFor(() => {
				expect(socketMock.editUpdate).toHaveBeenCalledWith(
					'q-1',
					'edited text',
					null
				)
			})

			// The retried entry fails before StartItem again: its old
			// transient bubble is replaced, not stacked.
			capturedOnEvent?.({
				type: 'error',
				data: { run_id: 'q-1', message: 'model unavailable' }
			})
			await tick()
			expect(page.getByText('model unavailable').elements()).toHaveLength(1)
		})

		it('loads a queue entry into the composer and submits edit_update instead of a prompt', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'original text',
							kind: 'prompt',
							status: 'queued',
							model: { id: 'm1', provider_id: 'p1' }
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused({
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: { id: 'm1', provider_id: 'p1' }
			})

			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			await vi.waitFor(() => {
				expect(socketMock.editBegin).toHaveBeenCalledWith('q-1')
			})

			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')
			await textarea.fill('edited text')
			await userEvent.type(textarea, '{Enter}')

			await vi.waitFor(() => {
				expect(socketMock.editUpdate).toHaveBeenCalledWith(
					'q-1',
					'edited text',
					{ id: 'm1', providerId: 'p1' }
				)
			})
			expect(socketMock.sendPrompt).not.toHaveBeenCalled()
		})

		it('submits an edit with the Send button while the lane is working', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			const item: QueueItem = {
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: { id: 'm1', provider_id: 'p1' }
			}
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [item], held: false }
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused(item)

			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			await expect
				.element(page.getByRole('button', { name: /^Send$/ }))
				.toBeVisible()
			const stop = page.getByRole('button', { name: 'Stop' })
			await expect.element(stop).toBeVisible()
			await stop.click()
			await vi.waitFor(() => {
				expect(socketMock.sendInterrupt).toHaveBeenCalledTimes(1)
			})
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')
			await textarea.fill('edited while busy')
			await page.getByRole('button', { name: /^Send$/ }).click()

			await vi.waitFor(() => {
				expect(socketMock.editUpdate).toHaveBeenCalledWith(
					'q-1',
					'edited while busy',
					{ id: 'm1', providerId: 'p1' }
				)
			})
			expect(socketMock.sendPrompt).not.toHaveBeenCalled()
		})

		it('keeps the draft when clicking edit on the entry already being edited', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			socketMock.editBegin.mockClear()
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'original text',
							kind: 'prompt',
							status: 'queued',
							model: null
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused({
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: null
			})
			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')
			await textarea.fill('edited text')
			await page.getByRole('button', { name: 'Edit queued entry' }).click()

			expect(socketMock.editBegin).toHaveBeenCalledTimes(1)
			await expect.element(textarea).toHaveValue('edited text')
		})

		it('keeps an edit-loaded draft when edit_update is rejected', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'original text',
							kind: 'prompt',
							status: 'queued',
							model: null
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused({
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: null
			})
			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')

			socketMock.editUpdate.mockResolvedValueOnce({
				accepted: false,
				error: 'item is not paused'
			})
			await textarea.fill('edited text')
			await userEvent.type(textarea, '{Enter}')

			await vi.waitFor(() => {
				expect(socketMock.editUpdate).toHaveBeenCalledWith(
					'q-1',
					'edited text',
					null
				)
			})
			await expect.element(textarea).toHaveValue('edited text')
			expect(socketMock.sendPrompt).not.toHaveBeenCalled()
		})

		it('keeps text typed while an edit_update is in flight', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'original text',
							kind: 'prompt',
							status: 'queued',
							model: null
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused({
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: null
			})
			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')

			const updateGate = Promise.withResolvers<QueueOperation>()
			socketMock.editUpdate.mockImplementationOnce(() => updateGate.promise)
			await textarea.fill('edited text')
			await userEvent.type(textarea, '{Enter}')
			await vi.waitFor(() => {
				expect(socketMock.editUpdate).toHaveBeenCalledWith(
					'q-1',
					'edited text',
					null
				)
			})

			await userEvent.type(textarea, ' plus')
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'edited text',
							kind: 'prompt',
							status: 'queued',
							model: null
						}
					],
					held: false
				}
			})
			updateGate.resolve({ accepted: true, itemId: 'q-1' })

			await expect.element(textarea).toHaveValue('edited text plus')
			expect(socketMock.sendPrompt).not.toHaveBeenCalled()
		})

		it('clears an edit-loaded draft when the edit session is lost', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'original text',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused({
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued'
			})
			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')

			// The edited entry vanishes: the store clears editingItemId,
			// and the page must drop the loaded draft with it.
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [], held: false }
			})
			await expect.element(textarea).toHaveValue('')
			await userEvent.type(textarea, '{Enter}')
			expect(socketMock.sendPrompt).not.toHaveBeenCalled()
			expect(socketMock.editUpdate).not.toHaveBeenCalled()
		})

		it('clears an edit-loaded draft on an in-place agent switch', async () => {
			const first = render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'original text',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused({
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued'
			})
			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			const textarea = page.getByPlaceholder('Enter your query!')
			await expect.element(textarea).toHaveValue('original text')

			await first.rerender({
				data: createMockData({
					agent: { id: 'other-agent', name: 'Other', icon: 'bot' }
				})
			})
			await expect.element(textarea).toHaveValue('')
			await userEvent.type(textarea, '{Enter}')
			expect(socketMock.sendPrompt).not.toHaveBeenCalled()
			expect(socketMock.editUpdate).not.toHaveBeenCalled()
		})

		it('shows the held line with waiting work and hides the block without it', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'waiting',
							kind: 'prompt',
							status: 'paused',
							pause_reason: 'model failed'
						}
					],
					held: true
				}
			})

			const hold =
				'Held — send a prompt or use send on a queued entry to continue.'
			await expect.element(page.getByText(hold)).toBeVisible()

			// The queue block exists only with waiting work — an empty
			// snapshot removes it whole, hold line included.
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [], held: false }
			})
			await vi.waitFor(() => {
				expect(page.getByText(hold).elements()).toHaveLength(0)
			})
		})

		it('shows the in-stream compacting marker while send-now stays enabled', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'waiting behind compaction',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			capturedOnState?.('live')
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: false,
					compacting: true,
					reasoning: false,
					model: ''
				}
			})

			await expect.element(page.getByText('Compacting')).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /send now/i }))
				.toBeEnabled()

			// Clearing the flag drops the marker and leaves the action
			// enabled.
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			await vi.waitFor(() => {
				expect(page.getByText('Compacting').elements()).toHaveLength(0)
			})
			await expect
				.element(page.getByRole('button', { name: /send now/i }))
				.toBeEnabled()
		})

		it('replaces the projection wholesale on each snapshot', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'about to run',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('about to run')).toBeVisible()

			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			await vi.waitFor(() => {
				expect(page.getByText('about to run').elements()).toHaveLength(0)
			})
		})

		it('hides the preparing entry until item_started commits the user row', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'claimed already',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('claimed already')).toBeVisible()

			// The claim snapshot hides the preparing entry from the queue,
			// and the start lifecycle event commits its user row into the
			// transcript.
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle({
				kind: 'item_started',
				itemId: 'q-1',
				threadId: 'thread-1',
				userMessageId: 'u-1',
				rows: [row('u-1', 'user', 'claimed already')]
			})

			await vi.waitFor(() => {
				expect(
					page.getByRole('list', { name: 'Pending prompts' }).elements()
				).toHaveLength(0)
			})
			await expect
				.element(page.getByText('claimed already', { exact: true }))
				.toBeVisible()
		})

		it('drops the previous agent’s projection on an in-place switch', async () => {
			const first = render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'belongs to the old lane',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			capturedOnEvent?.({
				type: 'message_chunk',
				data: { id: 'msg-1', delta: 'old lane text', seq: 1 }
			})
			await expect
				.element(page.getByText('belongs to the old lane'))
				.toBeVisible()
			await expect.element(page.getByText('old lane text')).toBeVisible()

			// Away and back: the superagent surface remounts without any
			// frames, so anything still on screen is the previous lane's
			// leaked projection.
			await first.rerender({
				data: createMockData({
					agent: { id: 'other-agent', name: 'Other', icon: 'bot' }
				})
			})
			await first.rerender({ data: createMockData() })

			await vi.waitFor(() => {
				expect(
					page.getByRole('list', { name: 'Pending prompts' }).elements()
				).toHaveLength(0)
			})
			expect(page.getByText('belongs to the old lane').elements()).toHaveLength(
				0
			)
			expect(page.getByText('old lane text').elements()).toHaveLength(0)
		})

		it('shows the user row when item_started commits it', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'queue me then run{Enter}')

			// The mock follows the gateway order: the claim hides the
			// preparing entry with an empty queue snapshot, then item_started
			// commits the user row before any message chunk is fed.
			await expect.element(page.getByText('queue me then run')).toBeVisible()
		})

		it('shows Stop from lane_status.working alone while no queue item is projected', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})

			await expect
				.element(page.getByRole('button', { name: /^Stop$/ }))
				.toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /^Send$/ }))
				.not.toBeInTheDocument()
		})

		it('shows Send while an error-paused queue holds pending items', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-1',
							content: 'held by pause',
							kind: 'prompt',
							status: 'paused',
							pause_reason: 'model failed'
						}
					],
					held: false
				}
			})

			await expect
				.element(page.getByRole('button', { name: /^Send$/ }))
				.toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /^Stop$/ }))
				.not.toBeInTheDocument()
		})

		it('reduces replayed sync batches exactly like live events', async () => {
			render(AgentPageTestWrapper, {
				data: createMockData({ thread: createThread([]) })
			})

			// A reconnect replays what the device missed; the batch's events
			// go through the same reducer as live frames, so the committed
			// interruption notice lands in the thread.
			lifecyclePos += 1
			capturedOnEvent?.({
				type: 'sync_batch',
				data: {
					cursor: `v1:test:${lifecyclePos}`,
					events: [
						{
							pos: lifecyclePos,
							batchEnd: true,
							kind: 'item_finished',
							itemId: 'q-replayed',
							itemKind: 'prompt',
							threadId: 'thread-1',
							outcome: 'interrupted',
							reason: 'service_restart',
							rows: [
								{
									id: 'err-replayed',
									role: 'error',
									content: 'interrupted by service restart',
									createdAt: new Date().toISOString()
								}
							]
						}
					]
				}
			})

			await expect
				.element(page.getByText('interrupted by service restart'))
				.toBeVisible()
		})

		it('renders a replayed cancellation notice once, never a transcript row', async () => {
			// A cancelled item minted no row, so the event itself is the
			// notice: it names the submission that never ran, and a
			// repeated replay of the same event renders it once.
			render(AgentPageTestWrapper, {
				data: createMockData({
					thread: {
						threadId: 'thread-1',
						items: [row('msg-1', 'user', 'existing run')],
						nextCursor: null
					}
				})
			})
			const deliver = () => {
				capturedOnEvent?.({
					type: 'sync_batch',
					data: {
						cursor: `v1:test:${lifecyclePos}`,
						events: [
							{
								pos: lifecyclePos,
								batchEnd: true,
								kind: 'item_finished',
								itemId: 'q-cancelled',
								itemKind: 'prompt',
								threadId: 'thread-1',
								outcome: 'cancelled',
								reason: 'service_restart',
								content: 'queued words that never ran'
							}
						]
					}
				})
			}
			deliver()
			deliver()

			await expect
				.element(
					page.getByText(
						'cancelled (service_restart): queued words that never ran'
					)
				)
				.toBeVisible()
			const all = [...document.querySelectorAll('*')].filter(
				(el) =>
					el.textContent ===
						'cancelled (service_restart): queued words that never ran' &&
					el.children.length === 0
			).length
			expect(all).toBe(1)
		})

		it('applies the sync hand-off: queue and active run replace stale state', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [
						{
							id: 'q-stale',
							content: 'stale waiting',
							kind: 'prompt',
							status: 'queued'
						}
					],
					held: false
				}
			})
			await expect.element(page.getByText('stale waiting')).toBeVisible()

			sendSyncReady(
				{},
				{
					item_id: 'q-live',
					user_message_id: 'u-live',
					content: 'running prompt',
					text: 'partial ',
					last_seq: 2
				},
				{
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			)

			// The hand-off replaces the queue wholesale — the stale
			// waiting row is gone — and restores the active run's
			// user row and streamed prefix.
			await vi.waitFor(() => {
				expect(page.getByText('stale waiting').elements()).toHaveLength(0)
			})
			await expect
				.element(page.getByText('running prompt', { exact: true }))
				.toBeVisible()
			await expect
				.element(page.getByText('partial', { exact: true }))
				.toBeVisible()

			// The restored stream continues after the prefix's last
			// sequence, and the run keeps the composer busy.
			sendChunk('q-live', 'answer', 3)
			await expect.element(page.getByText('partial answer')).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: 'Stop' }))
				.toBeVisible()
		})

		it('keeps a stored prefix user row above committed rows after reconnect', async () => {
			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({
					thread: {
						threadId: 'thread-1',
						items: [
							row('u-live', 'user', 'running prompt'),
							toolRow('tool-1', 'q-live', 'call-1', 'web_search', '{}', 'done')
						],
						nextCursor: null
					}
				})
			})
			sendSyncReady(
				{},
				{
					item_id: 'q-live',
					user_message_id: 'u-live',
					content: 'running prompt',
					text: 'partial answer',
					last_seq: 2
				},
				{
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			)

			await expect
				.element(page.getByText('partial answer', { exact: true }))
				.toBeVisible()
			await vi.waitFor(() => {
				const texts = rowTexts(container)
				const userIdx = texts.findIndex((t) => t.includes('running prompt'))
				const toolIdx = texts.findIndex((t) => t.includes('web_search'))
				const answerIdx = texts.findIndex((t) => t.includes('partial'))
				expect(userIdx).toBeGreaterThanOrEqual(0)
				expect(toolIdx).toBeGreaterThan(userIdx)
				expect(answerIdx).toBeGreaterThan(toolIdx)
			})
			expect(
				page.getByText('running prompt', { exact: true }).elements()
			).toHaveLength(1)
		})

		it('rehydrates the compacting pulse after a mid-compaction reconnect', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			// A reconnect while the lane summarizes: the hand-off
			// carries the compacting signal, and no lane_status frame
			// follows — the gateway broadcasts it on change only.
			sendSyncReady({}, undefined, {
				active: true,
				working: true,
				compacting: true,
				reasoning: false,
				model: ''
			})

			// The snapshot re-feeds the lane's own signal: the
			// in-stream marker is minted from the hand-off itself.
			await expect.element(page.getByText('Compacting')).toBeVisible()
		})
	})

	describe('session commands', () => {
		it('renders the divider and follows the committed thread', async () => {
			const threadPage = createThread(
				[
					{ id: 'thread-1', role: 'divider', content: 'New session' },
					{ id: 'msg-1', role: 'user', content: 'first session' }
				],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			await expect.element(page.getByText('first session')).toBeVisible()

			// /new commits: the divider lands in the display at once.
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			await vi.waitFor(() => {
				expect(page.getByText('New session').elements()).toHaveLength(2)
			})

			// The next run starts in the new thread: its start and settle
			// ride lifecycle events pinned to thread-2, landing below the
			// boundary — no refetch tells the display where they go.
			sendLifecycle(
				{
					kind: 'item_started',
					itemId: 'run-2',
					threadId: 'thread-2',
					userMessageId: 'u-2',
					rows: [row('u-2', 'user', 'second session')]
				},
				itemFinished(
					'run-2',
					[
						row('u-2', 'user', 'second session'),
						row('a-2', 'assistant', 'answer')
					],
					{ threadId: 'thread-2' }
				)
			)
			await vi.waitFor(() => {
				expect(page.getByText('second session').elements()).toHaveLength(1)
				expect(page.getByText('New session').elements()).toHaveLength(2)
				const texts = rowTexts(container)
				const firstIdx = texts.findIndex((t) => t.includes('first session'))
				const dividerIdx = texts
					.map((t) => t.includes('New session'))
					.lastIndexOf(true)
				const secondIdx = texts.findIndex((t) => t.includes('second session'))
				expect(dividerIdx).toBeGreaterThan(firstIdx)
				expect(secondIdx).toBeGreaterThan(dividerIdx)
			})
		})

		it('keeps a delayed old-thread settle above the newer divider', async () => {
			const threadPage = createThread(
				[
					{ id: 'm-1', role: 'user', content: 'old prompt' },
					{ id: 'm-2', role: 'assistant', content: 'old answer' }
				],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			await expect.element(page.getByText('old answer')).toBeVisible()

			// The old run claims and starts in thread-1, then /new commits
			// while it runs, then its terminal event lands late.
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle({
				kind: 'item_started',
				itemId: 'run-1',
				threadId: 'thread-1',
				userMessageId: 'm-1',
				rows: [row('m-1', 'user', 'old prompt')]
			})
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			sendLifecycle(
				itemFinished('run-1', [row('m-2', 'assistant', 'old answer')])
			)

			await vi.waitFor(() => {
				const texts = rowTexts(container)
				const dividerIdx = texts.findIndex((t) => t.includes('New session'))
				const oldIdx = texts.findIndex((t) => t.includes('old answer'))
				expect(oldIdx).toBeGreaterThanOrEqual(0)
				expect(dividerIdx).toBeGreaterThan(oldIdx)
			})
			// The late rows stayed pinned to the thread the run ran in.
			expect(page.getByText('New session').elements()).toHaveLength(1)
			expect(page.getByText('old answer').elements()).toHaveLength(1)
		})

		it('mints no user row for a queued command and stays busy', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [], held: false }
			})
			capturedOnEvent?.({
				type: 'lane_status',
				data: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				}
			})
			sendLifecycle({
				kind: 'item_started',
				itemId: 'cmd-1',
				itemKind: 'new_thread',
				threadId: 'thread-1'
			})

			await vi.waitFor(() => {
				// The command's start renders no prompt row in the transcript.
				expect(page.getByText('/new').elements()).toHaveLength(0)
			})
			await expect
				.element(page.getByRole('button', { name: 'Stop' }))
				.toBeVisible()
		})

		it('keeps the load-more cursor when a run settles', async () => {
			const threadPage = createThread(
				[
					{ id: 'msg-1', role: 'user', content: 'older prompt' },
					{ id: 'msg-2', role: 'assistant', content: 'older answer' }
				],
				{ nextCursor: 'thread-2:msg-1' }
			)

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			await expect.element(page.getByText('older prompt')).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.toBeVisible()

			sendLifecycle(
				itemFinished(
					'run-2',
					[
						row('msg-3', 'user', 'newer prompt'),
						row('msg-4', 'assistant', 'newer answer')
					],
					{ threadId: 'thread-2' }
				)
			)

			await vi.waitFor(() => {
				expect(page.getByText('newer answer').elements()).toHaveLength(1)
			})
			// The reader's loaded depth survives the settle: the button
			// still offers the older page the display started with.
			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.toBeVisible()
			expect(page.getByText('older prompt').elements()).toHaveLength(1)
		})

		it('settles once from the event, even when the queue transition follows', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle(
				{
					kind: 'item_started',
					itemId: 'run-1',
					threadId: 'thread-1',
					userMessageId: 'u-1',
					rows: [row('u-1', 'user', 'one prompt')]
				},
				itemFinished('run-1', [
					row('u-1', 'user', 'one prompt'),
					row('a-1', 'assistant', 'one answer')
				])
			)
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [], held: false }
			})

			await vi.waitFor(() => {
				expect(page.getByText('one answer').elements()).toHaveLength(1)
			})
			// The settle never refetches: only the model selector's
			// catalog request ever hits the API.
			const urls = vi.mocked(api.get).mock.calls.map(([url]) => String(url))
			expect(urls.filter((url) => url.includes('thread?'))).toEqual([])
		})

		it('keeps the divider above the new thread’s settled rows', async () => {
			const threadPage = createThread(
				[
					{ id: 'm-1', role: 'user', content: 'old prompt' },
					{ id: 'm-2', role: 'assistant', content: 'old answer' }
				],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			await expect.element(page.getByText('old answer')).toBeVisible()

			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			// The new thread's run settles from its event: its rows
			// carry no divider of their own — the boundary belongs to
			// the thread_changed event.
			sendLifecycle(
				itemFinished(
					'run-2',
					[
						row('u-2', 'user', 'new prompt'),
						row('a-2', 'assistant', 'new answer')
					],
					{ threadId: 'thread-2' }
				)
			)

			await vi.waitFor(() => {
				expect(rowTexts(container).map((t) => t.split('\n')[0])).toEqual([
					'old prompt',
					'old answer',
					'New session',
					'new prompt',
					'new answer'
				])
			})
			expect(page.getByText('New session').elements()).toHaveLength(1)
		})

		it('keeps consecutive dividers in order above the newest thread’s rows', async () => {
			const threadPage = createThread(
				[
					{ id: 'm-1', role: 'user', content: 'old prompt' },
					{ id: 'm-2', role: 'assistant', content: 'old answer' }
				],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			await expect.element(page.getByText('old answer')).toBeVisible()

			// Both boundaries arrived as command events — repeated empty
			// sessions — so the run's rows must land below both.
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			sendLifecycle(threadChanged('thread-3', 'thread-2'))
			// A prompt in the newest thread settles: its rows land below
			// both boundaries, which keep their order.
			sendLifecycle(
				itemFinished(
					'run-3',
					[
						row('u-3', 'user', 'newest prompt'),
						row('a-3', 'assistant', 'newest answer')
					],
					{ threadId: 'thread-3' }
				)
			)

			await vi.waitFor(() => {
				expect(rowTexts(container).map((t) => t.split('\n')[0])).toEqual([
					'old prompt',
					'old answer',
					'New session',
					'New session',
					'newest prompt',
					'newest answer'
				])
			})
			expect(page.getByText('New session').elements()).toHaveLength(2)
		})

		it('keeps the loaded cursor when a run adopts a new thread', async () => {
			const threadPage = createThread(
				[
					{ id: 'm-1', role: 'user', content: 'old prompt' },
					{ id: 'm-2', role: 'assistant', content: 'old answer' }
				],
				{ nextCursor: 'thread-1:m-1', threadId: 'thread-1' }
			)
			vi.mocked(api.get).mockReturnValue({
				json: async () => ({
					items: [
						{
							id: 'u-2',
							role: 'user',
							content: 'new prompt',
							createdAt: '2026-11-19T00:00:01.000Z'
						}
					],
					nextCursor: 'thread-1:',
					threadId: 'thread-2'
				})
			} as ApiResponsePromise)

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			await expect.element(page.getByText('old answer')).toBeVisible()

			sendLifecycle(
				itemFinished('run-2', [row('u-2', 'user', 'new prompt')], {
					threadId: 'thread-2'
				})
			)
			await vi.waitFor(() => {
				expect(page.getByText('new prompt').elements()).toHaveLength(1)
			})

			// The reader was mid-pagination: the settle must not rewind
			// the position to the new thread's own continuation.
			await page.getByRole('button', { name: /load more/i }).click()
			await vi.waitFor(() => {
				const calls = vi.mocked(api.get).mock.calls
				expect(calls.at(-1)?.[1]).toMatchObject({
					searchParams: { cursor: 'thread-1:m-1' }
				})
			})
		})

		it('schedules no refresh for a command transition', async () => {
			const threadPage = createThread(
				[{ id: 'm-1', role: 'user', content: 'old prompt' }],
				{ threadId: 'thread-1' }
			)
			render(AgentPageTestWrapper, {
				data: createMockData({ thread: threadPage })
			})
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [], held: false }
			})

			// The command's artifact is the divider event; only the
			// model selector's catalog request ever hits the API.
			await vi.waitFor(() => {
				const urls = vi.mocked(api.get).mock.calls.map(([url]) => String(url))
				expect(urls.filter((url) => url.includes('thread?'))).toEqual([])
			})
			expect(page.getByText('New session').elements()).toHaveLength(1)
		})

		it('keeps a late old-thread settle above two newer boundaries', async () => {
			const seed = createThread(
				[{ id: 'm-1', role: 'user', content: 'old prompt' }],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: seed })
			})
			await expect.element(page.getByText('old prompt')).toBeVisible()

			// The run claims and starts in thread-1 …
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle({
				kind: 'item_started',
				itemId: 'run-1',
				threadId: 'thread-1',
				userMessageId: 'm-1',
				rows: [row('m-1', 'user', 'old prompt')]
			})
			// … two switches commit, then its terminal event lands late.
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			sendLifecycle(threadChanged('thread-3', 'thread-2'))
			sendLifecycle(
				itemFinished('run-1', [row('m-2', 'assistant', 'late answer')])
			)

			// The late rows land inside thread-1's position — above both
			// boundaries — and the boundaries keep their chain order.
			await vi.waitFor(() => {
				expect(rowTexts(container)).toEqual([
					'old prompt',
					'late answer',
					'New session',
					'New session'
				])
			})
			expect(page.getByText('late answer').elements()).toHaveLength(1)

			// The next prompt runs in the thread the reader follows: its
			// rows land below both boundaries.
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle(
				{
					kind: 'item_started',
					itemId: 'run-2',
					threadId: 'thread-3',
					userMessageId: 'u-9',
					rows: [row('u-9', 'user', 'next prompt')]
				},
				itemFinished(
					'run-2',
					[
						row('u-9', 'user', 'next prompt'),
						row('a-9', 'assistant', 'next answer')
					],
					{ threadId: 'thread-3' }
				)
			)
			await vi.waitFor(() => {
				expect(rowTexts(container)).toEqual([
					'old prompt',
					'late answer',
					'New session',
					'New session',
					'next prompt',
					'next answer'
				])
			})
		})

		it('lands a late middle-thread settle between its boundaries', async () => {
			const seed = createThread(
				[{ id: 'm-1', role: 'user', content: 'old prompt' }],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: seed })
			})
			await expect.element(page.getByText('old prompt')).toBeVisible()

			// The switch into thread-2 commits, then the run claims and
			// starts there …
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle({
				kind: 'item_started',
				itemId: 'run-1',
				threadId: 'thread-2',
				userMessageId: 'm-2',
				rows: [row('m-2', 'user', 'ask T2')]
			})
			// … and the surface moves on to thread-3 before the run's
			// terminal event arrives.
			sendLifecycle(threadChanged('thread-3', 'thread-2'))
			sendLifecycle(
				itemFinished(
					'run-1',
					[
						row('m-2', 'user', 'ask T2'),
						row('m-3', 'assistant', 'late T2 answer')
					],
					{ threadId: 'thread-2' }
				)
			)

			// The late rows land inside thread-2's position — above the
			// thread-3 boundary, below thread-2's own.
			await vi.waitFor(() => {
				expect(rowTexts(container)).toEqual([
					'old prompt',
					'New session',
					'ask T2',
					'late T2 answer',
					'New session'
				])
			})
			expect(page.getByText('late T2 answer').elements()).toHaveLength(1)

			// The next prompt runs in the thread the reader follows: its
			// rows land below the newest boundary.
			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle(
				{
					kind: 'item_started',
					itemId: 'run-2',
					threadId: 'thread-3',
					userMessageId: 'u-9',
					rows: [row('u-9', 'user', 'next prompt')]
				},
				itemFinished(
					'run-2',
					[
						row('u-9', 'user', 'next prompt'),
						row('a-9', 'assistant', 'next answer')
					],
					{ threadId: 'thread-3' }
				)
			)
			await vi.waitFor(() => {
				expect(rowTexts(container)).toEqual([
					'old prompt',
					'New session',
					'ask T2',
					'late T2 answer',
					'New session',
					'next prompt',
					'next answer'
				])
			})
		})

		it('keeps an exhausted oldest cursor exhausted across settles and commands', async () => {
			const seed = createThread(
				[{ id: 'm-1', role: 'user', content: 'only prompt' }],
				{ nextCursor: null, threadId: 'thread-1' }
			)

			render(AgentPageTestWrapper, {
				data: createMockData({ thread: seed })
			})
			await expect.element(page.getByText('only prompt')).toBeVisible()

			sendLifecycle(
				itemFinished('run-1', [
					row('m-1', 'user', 'only prompt'),
					row('a-1', 'assistant', 'only answer')
				])
			)
			await vi.waitFor(() => {
				expect(page.getByText('only answer').elements()).toHaveLength(1)
			})
			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.not.toBeInTheDocument()

			sendLifecycle(threadChanged('thread-2', 'thread-1'))

			// Still exhausted: the command adds a boundary, not history.
			await expect.element(page.getByText('New session')).toBeVisible()
			await expect
				.element(page.getByRole('button', { name: /load more/i }))
				.not.toBeInTheDocument()
		})

		it('orders equal-timestamp boundaries by chain, not createdAt', async () => {
			const seed = createThread(
				[{ id: 'm-1', role: 'user', content: 'old prompt' }],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: seed })
			})
			await expect.element(page.getByText('old prompt')).toBeVisible()

			capturedOnEvent?.({
				type: 'queue_state',
				data: {
					items: [],
					held: false
				}
			})
			sendLifecycle({
				kind: 'item_started',
				itemId: 'run-1',
				threadId: 'thread-1',
				userMessageId: 'm-1',
				rows: [row('m-1', 'user', 'old prompt')]
			})
			// Two switches whose boundaries carry the SAME timestamp: the
			// chain order is the only truth.
			sendLifecycle(threadChanged('thread-2', 'thread-1'))
			sendLifecycle(threadChanged('thread-3', 'thread-2'))
			// The older thread's terminal event lands afterwards.
			sendLifecycle(
				itemFinished('run-1', [row('a-1', 'assistant', 'old answer')])
			)

			await vi.waitFor(() => {
				expect(rowTexts(container)).toEqual([
					'old prompt',
					'old answer',
					'New session',
					'New session'
				])
			})
			expect(page.getByText('old answer').elements()).toHaveLength(1)
		})

		it('freezes a persist-failed run’s live rows above the boundary', async () => {
			const seed = createThread(
				[{ id: 'm-1', role: 'user', content: 'old prompt' }],
				{ threadId: 'thread-1' }
			)

			const { container } = render(AgentPageTestWrapper, {
				data: createMockData({ thread: seed })
			})
			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'ask A{Enter}')
			await expect.element(page.getByText('ask A')).toBeVisible()

			// The run calls a tool and streams an answer in thread-1 —
			// then its journal write fails, so no terminal event will
			// ever commit rows for it. The queued /new still runs.
			sendLifecycle({
				kind: 'tool_started',
				itemId: 'q-test',
				invocationId: 'inv-1',
				callId: 'call-1',
				toolName: 'search',
				toolArgs: '{"q":"x"}'
			})
			sendChunk('q-test', 'answer ', 1)
			sendLifecycle(threadChanged('thread-2', 'thread-1'))

			// The tail is frozen above the boundary at once: one user
			// row, one tool line, one answer, then the boundary — the
			// live rows are all the run will ever have.
			await vi.waitFor(() => {
				expect(rowTexts(container)).toHaveLength(5)
			})
			expect(rowTexts(container)[0]).toBe('old prompt')
			expect(rowTexts(container)[1]).toContain('ask A')
			expect(rowTexts(container)[2]).toContain('search')
			expect(rowTexts(container)[3]).toContain('answer')
			expect(rowTexts(container)[4]).toBe('New session')
			expect(page.getByText('ask A').elements()).toHaveLength(1)
			expect(page.getByText(/search/).elements()).toHaveLength(1)

			// The boundary does not swallow later committed work: the
			// next run in the new thread settles from its event, below
			// the divider, still once each.
			sendLifecycle(
				itemFinished(
					'run-2',
					[
						row('u-2', 'user', 'next prompt'),
						row('a-2', 'assistant', 'next answer')
					],
					{ threadId: 'thread-2' }
				)
			)
			await vi.waitFor(() => {
				expect(rowTexts(container)).toEqual([
					'old prompt',
					'ask A',
					'search {"q":"x"}',
					'answer',
					'New session',
					'next prompt',
					'next answer'
				])
			})
		})
	})

	describe('model selector browser persistence', () => {
		const storageKey = 'ava.model._superagent'

		it('restores the saved selection on load', async () => {
			localStorage.setItem(
				storageKey,
				JSON.stringify({ id: 'gpt-4o', providerId: 'p-1' })
			)

			render(AgentPageTestWrapper, { data: createMockData() })

			await expect
				.element(page.getByRole('combobox'))
				.toHaveTextContent('gpt-4o')
		})

		it('forgets a stored selection the catalog no longer carries', async () => {
			localStorage.setItem(
				storageKey,
				JSON.stringify({ id: 'gone-model', providerId: 'nope' })
			)

			render(AgentPageTestWrapper, { data: createMockData() })

			// The phantom cannot be displayed or submitted: the
			// catalog check reverts the lane to default routing and
			// drops the stored pair.
			await vi.waitFor(() => {
				expect(localStorage.getItem(storageKey)).toBeNull()
			})
			await expect
				.element(page.getByRole('combobox'))
				.toHaveTextContent('Default')
		})

		it('persists the picked model', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })

			await page.getByRole('combobox').click()
			await page.getByRole('option', { name: 'gpt-4o-mini' }).click()

			expect(localStorage.getItem(storageKey)).toBe(
				JSON.stringify({ id: 'gpt-4o-mini', providerId: 'p-1' })
			)
		})

		it('picking Default clears the stored selection', async () => {
			localStorage.setItem(
				storageKey,
				JSON.stringify({ id: 'gpt-4o', providerId: 'p-1' })
			)
			render(AgentPageTestWrapper, { data: createMockData() })

			await page.getByRole('combobox').click()
			await page.getByRole('option', { name: 'Default' }).click()

			expect(localStorage.getItem(storageKey)).toBeNull()
			await expect
				.element(page.getByRole('combobox'))
				.toHaveTextContent('Default')
		})

		it('the selection rides the prompt frame', async () => {
			render(AgentPageTestWrapper, { data: createMockData() })
			await page.getByRole('combobox').click()
			await page.getByRole('option', { name: 'gpt-4o-mini' }).click()

			const textarea = page.getByPlaceholder('Enter your query!')
			await textarea.click()
			await userEvent.type(textarea, 'hello{Enter}')

			await vi.waitFor(() => {
				expect(socketMock.sendPrompt).toHaveBeenCalledWith(
					'hello',
					{
						id: 'gpt-4o-mini',
						providerId: 'p-1'
					},
					expect.any(String)
				)
			})
		})

		it('does not overwrite the saved model when loading a queue entry for edit', async () => {
			const saved = JSON.stringify({ id: 'gpt-4o', providerId: 'p-1' })
			localStorage.setItem(storageKey, saved)
			render(AgentPageTestWrapper, { data: createMockData() })
			const item: QueueItem = {
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: { id: 'gpt-4o-mini', provider_id: 'p-1' }
			}
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [item], held: false }
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused(item)

			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			await vi.waitFor(() => {
				expect(socketMock.editBegin).toHaveBeenCalledWith('q-1')
			})
			await expect
				.element(page.getByRole('combobox'))
				.toHaveTextContent('gpt-4o-mini')
			expect(localStorage.getItem(storageKey)).toBe(saved)
		})

		it('does not clear the saved model when loading a default-routed entry for edit', async () => {
			const saved = JSON.stringify({ id: 'gpt-4o', providerId: 'p-1' })
			localStorage.setItem(storageKey, saved)
			render(AgentPageTestWrapper, { data: createMockData() })
			const item: QueueItem = {
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: null
			}
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [item], held: false }
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused(item)

			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			await vi.waitFor(() => {
				expect(socketMock.editBegin).toHaveBeenCalledWith('q-1')
			})
			await expect
				.element(page.getByRole('combobox'))
				.toHaveTextContent('Default')
			expect(localStorage.getItem(storageKey)).toBe(saved)
		})
		it('preserves the saved default when edit loads a model the catalog no longer carries', async () => {
			const saved = JSON.stringify({ id: 'gpt-4o', providerId: 'p-1' })
			localStorage.setItem(storageKey, saved)
			render(AgentPageTestWrapper, { data: createMockData() })
			const item: QueueItem = {
				id: 'q-1',
				content: 'original text',
				kind: 'prompt',
				status: 'queued',
				model: { id: 'gone-model', provider_id: 'p-x' }
			}
			capturedOnEvent?.({
				type: 'queue_state',
				data: { items: [item], held: false }
			})
			await expect.element(page.getByText('original text')).toBeVisible()
			respondWithPaused(item)

			await page.getByRole('button', { name: 'Edit queued entry' }).click()
			await expect
				.element(page.getByRole('combobox'))
				.toHaveTextContent('Default')
			expect(localStorage.getItem(storageKey)).toBe(saved)
		})
	})
})
