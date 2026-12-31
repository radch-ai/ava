import { describe, expect, it, vi } from 'vitest'
import type {
	AgentSocketEvent,
	AgentSocketState,
	QueueOperation
} from '#lib/services/agent/ws'
import type { ThreadMessage } from '#lib/types/agent'
import type { QueueItem } from '#lib/types/gen/wstypes.gen'

// The store's socket is a recording fake; the thread fetch is gated so a
// loadMore can straddle a newer snapshot — the race the epoch guard
// closes.

const captured = vi.hoisted(() => ({
	onEvent: [] as ((event: AgentSocketEvent) => void)[],
	onState: [] as ((state: AgentSocketState) => void)[],
	get: vi.fn(),
	sendPrompt: vi.fn(),
	sendNow: vi.fn(),
	editBegin: vi.fn(),
	editUpdate: vi.fn(),
	sendInterrupt: vi.fn(),
	sendStopSubagent: vi.fn(),
	close: vi.fn()
}))

vi.mock('#lib/services/agent/ws', () => ({
	createAgentSocket: vi.fn(
		(
			_agentId: string,
			onEvent: (event: AgentSocketEvent) => void,
			_onState: (state: AgentSocketState) => void
		) => {
			captured.onEvent.push(onEvent)
			captured.onState.push(_onState)
			return {
				sendPrompt: captured.sendPrompt,
				sendNow: captured.sendNow,
				editBegin: captured.editBegin,
				editUpdate: captured.editUpdate,
				sendInterrupt: captured.sendInterrupt,
				sendStopSubagent: captured.sendStopSubagent,
				close: captured.close
			}
		}
	)
}))

vi.mock('#lib/services/api', () => ({ api: { get: captured.get } }))

import { createConversation } from '#lib/services/agent/conversation.svelte'

function item(id: string, content: string): ThreadMessage {
	return {
		id,
		role: 'user',
		content,
		createdAt: '2026-11-21T00:00:00.000Z'
	}
}

interface ThreadPage {
	threadId: string
	items: ThreadMessage[]
	nextCursor: string | null
}

function page(
	threadId: string,
	items: ThreadMessage[],
	nextCursor: string | null
): ThreadPage {
	return { threadId, items, nextCursor }
}

describe('createConversation loadMore', () => {
	it('merges an older page above the current segment on the happy path', async () => {
		captured.get.mockImplementationOnce(() => ({
			json: async () => page('t-1', [item('old-1', 'older')], null)
		}))
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'newest')], 'c-1')
		})
		await store.loadMore()
		expect(store.threadItems.map((m) => m.content)).toEqual(['older', 'newest'])
		expect(store.historyCursor).toBeNull()
		expect(store.isLoadingMore).toBe(false)
	})

	it('discards a page that lands after a newer snapshot replaced the projection', async () => {
		let release: (() => void) | undefined
		captured.get.mockImplementationOnce(() => ({
			json: async () => {
				await new Promise<void>((resolve) => {
					release = resolve
				})
				return page('t-1', [item('old-1', 'stale page')], 'c-0')
			}
		}))
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], 'c-1')
		})

		const pending = store.loadMore()
		// While the page is in flight, the authoritative baseline
		// replaces the projection and its cursor.
		captured.onEvent.at(-1)?.({
			type: 'sync_snapshot',
			data: {
				cursor: 'v1:h:9',
				page: page('t-2', [item('m-9', 'snapshot row')], 'c-2')
			}
		})
		release?.()
		await pending

		expect(store.threadItems.map((m) => m.content)).toEqual(['snapshot row'])
		expect(store.historyCursor).toBe('c-2')
		expect(store.isLoadingMore).toBe(false)
	})
})

describe('createConversation committed-row visibility', () => {
	it('never places a structure-only empty assistant row — the marker predicate must not pin it as a permanent Thinking stand-in', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:3',
				events: [
					{
						kind: 'message_committed',
						itemId: 'run-1',
						threadId: 't-1',
						pos: 3,
						batchEnd: true,
						rows: [{ id: 'struct-1', role: 'assistant', content: '' }]
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.id)).toEqual(['m-1'])

		// The turn's visible rows still place, and a later snapshot
		// converges on the same projection.
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:4',
				events: [
					{
						kind: 'tool_finished',
						itemId: 'run-1',
						threadId: 't-1',
						invocationId: 'inv-1',
						pos: 4,
						batchEnd: true,
						rows: [
							{
								id: 'tool-1',
								role: 'tool',
								content: '',
								tool: {
									callId: 'call-1',
									name: 'ddg',
									args: '{}',
									result: 'ok'
								}
							}
						]
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.id)).toEqual(['m-1', 'tool-1'])
	})

	it('marks a committed call item pending in place and replaces it in place on finish', () => {
		const callItem = {
			id: 'a-1:call-1',
			runId: 'run-1',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:00.000Z',
			tool: {
				callId: 'call-1',
				name: 'web_search',
				args: '{"q":"x"}',
				result: ''
			}
		}
		const store = createConversation('a', {
			thread: page(
				't-1',
				[item('m-1', 'before'), callItem, item('m-2', 'after')],
				null
			)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:4',
				events: [
					{
						kind: 'tool_started',
						itemId: 'run-1',
						threadId: 't-1',
						invocationId: 'inv-1',
						callId: 'call-1',
						toolName: 'web_search',
						toolArgs: '{"q":"x"}',
						pos: 4,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.id)).toEqual([
			'm-1',
			'a-1:call-1',
			'm-2'
		])
		expect(store.threadItems[1].pending).toBe(true)
		expect(store.liveItems).toHaveLength(0)

		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:5',
				events: [
					{
						kind: 'tool_finished',
						itemId: 'run-1',
						threadId: 't-1',
						invocationId: 'inv-1',
						callId: 'call-1',
						pos: 5,
						batchEnd: true,
						rows: [
							{
								...callItem,
								tool: { ...callItem.tool, result: 'ok' }
							}
						]
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.id)).toEqual([
			'm-1',
			'a-1:call-1',
			'm-2'
		])
		expect(store.threadItems[1].pending).toBeUndefined()
		expect(store.threadItems[1].tool?.result).toBe('ok')
	})

	it('keeps duplicate provider call ids scoped to their own run when no committed item exists', () => {
		const oldCall = {
			id: 'a-0:call-1',
			runId: 'run-old',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:00.000Z',
			tool: {
				callId: 'call-1',
				name: 'web_search',
				args: '{}',
				result: 'old result'
			}
		}
		const store = createConversation('a', {
			thread: page('t-1', [oldCall], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:11',
				events: [
					{
						kind: 'tool_started',
						itemId: 'run-new',
						threadId: 't-1',
						invocationId: 'inv-new',
						callId: 'call-1',
						toolName: 'web_search',
						toolArgs: '{}',
						pos: 11,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems[0].pending).toBeUndefined()
		expect(store.threadItems[0].tool?.result).toBe('old result')
		expect(store.liveItems).toHaveLength(1)
		expect(store.liveItems[0]).toMatchObject({
			id: 'inv-new',
			runId: 'run-new',
			pending: true,
			tool: { callId: 'call-1', name: 'web_search', result: '' }
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:12',
				events: [
					{
						kind: 'tool_finished',
						itemId: 'run-new',
						invocationId: 'inv-new',
						pos: 12,
						batchEnd: true,
						toolResult: 'new result'
					}
				]
			}
		})
		expect(store.threadItems[0].pending).toBeUndefined()
		expect(store.threadItems[0].tool?.result).toBe('old result')
		expect(store.liveItems[0].pending).toBe(false)
		expect(store.liveItems[0].tool?.result).toBe('new result')
	})

	it('keeps duplicate provider call ids scoped to their own run on sync_ready', () => {
		const oldCall = {
			id: 'a-0:call-1',
			runId: 'run-old',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:00.000Z',
			tool: {
				callId: 'call-1',
				name: 'web_search',
				args: '{}',
				result: 'old result'
			}
		}
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'prompt'), oldCall], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'sync_ready',
			data: {
				cursor: 'v1:h:13',
				queue: { items: [], held: false },
				lane: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				},
				prefix: {
					item_id: 'run-new',
					text: '',
					last_seq: 0,
					invocations: [
						{
							invocation_id: 'inv-new',
							call_id: 'call-1',
							name: 'web_search',
							args: '{}',
							pending: true
						}
					]
				}
			}
		})
		expect(store.threadItems[1].pending).toBeUndefined()
		expect(store.threadItems[1].tool?.result).toBe('old result')
		expect(store.liveItems).toHaveLength(1)
		expect(store.liveItems[0]).toMatchObject({
			id: 'inv-new',
			runId: 'run-new',
			pending: true,
			tool: { callId: 'call-1', name: 'web_search', result: '' }
		})
	})

	it('clears pending only for the settled run when call ids repeat', () => {
		const oldCall = {
			id: 'a-old:call-1',
			runId: 'run-old',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:00.000Z',
			tool: { callId: 'call-1', name: 'web_search', args: '{}', result: '' }
		}
		const newCall = {
			id: 'a-new:call-1',
			runId: 'run-new',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:01.000Z',
			tool: { callId: 'call-1', name: 'web_search', args: '{}', result: '' }
		}
		const store = createConversation('a', {
			thread: page('t-1', [oldCall, newCall], null)
		})
		for (const runId of ['run-old', 'run-new']) {
			captured.onEvent.at(-1)?.({
				type: 'lifecycle',
				data: {
					cursor: `v1:h:${runId}`,
					events: [
						{
							kind: 'tool_started',
							itemId: runId,
							threadId: 't-1',
							invocationId: `inv-${runId}`,
							callId: 'call-1',
							toolName: 'web_search',
							toolArgs: '{}',
							pos: 14,
							batchEnd: true
						}
					]
				}
			})
		}
		expect(store.threadItems.map((m) => m.pending)).toEqual([true, true])
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:15',
				events: [
					{
						kind: 'item_finished',
						itemId: 'run-old',
						threadId: 't-1',
						outcome: 'failed',
						pos: 15,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.pending)).toEqual([undefined, true])
	})

	it('falls back to a live tool row when no committed call item exists', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:6',
				events: [
					{
						kind: 'tool_started',
						itemId: 'run-1',
						invocationId: 'inv-1',
						callId: 'call-x',
						toolName: 'web_search',
						toolArgs: '{}',
						pos: 6,
						batchEnd: true
					}
				]
			}
		})
		expect(store.liveItems).toHaveLength(1)
		expect(store.liveItems[0]).toMatchObject({
			id: 'inv-1',
			role: 'tool',
			pending: true,
			tool: { callId: 'call-x', name: 'web_search', args: '{}' }
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:7',
				events: [
					{
						kind: 'tool_finished',
						itemId: 'run-1',
						invocationId: 'inv-1',
						pos: 7,
						batchEnd: true,
						toolResult: 'done'
					}
				]
			}
		})
		expect(store.liveItems[0].pending).toBe(false)
		expect(store.liveItems[0].tool?.result).toBe('done')
	})

	it('clears the pending pulse when the run settles, keeping the call item', () => {
		const callItem = {
			id: 'a-1:call-1',
			runId: 'run-1',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:00.000Z',
			tool: { callId: 'call-1', name: 'web_search', result: '' }
		}
		const store = createConversation('a', {
			thread: page('t-1', [callItem], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:8',
				events: [
					{
						kind: 'tool_started',
						itemId: 'run-1',
						threadId: 't-1',
						invocationId: 'inv-1',
						callId: 'call-1',
						pos: 8,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems[0].pending).toBe(true)
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:9',
				events: [
					{
						kind: 'item_finished',
						itemId: 'run-1',
						threadId: 't-1',
						outcome: 'failed',
						pos: 9,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems[0].id).toBe('a-1:call-1')
		expect(store.threadItems[0].pending).toBeUndefined()
		expect(store.threadItems[0].tool?.result).toBe('')
	})

	it('marks the stored call item pending from a sync_ready prefix invocation', () => {
		const callItem = {
			id: 'a-1:call-1',
			runId: 'run-1',
			role: 'tool' as const,
			content: '',
			createdAt: '2026-11-21T00:00:00.000Z',
			tool: { callId: 'call-1', name: 'web_search', args: '{}', result: '' }
		}
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'prompt'), callItem], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'sync_ready',
			data: {
				cursor: 'v1:h:10',
				queue: { items: [], held: false },
				lane: {
					active: true,
					working: true,
					compacting: false,
					reasoning: false,
					model: ''
				},
				prefix: {
					item_id: 'run-1',
					text: '',
					last_seq: 0,
					invocations: [
						{
							invocation_id: 'inv-1',
							call_id: 'call-1',
							name: 'web_search',
							args: '{}',
							pending: true
						}
					]
				}
			}
		})
		expect(store.threadItems.map((m) => m.id)).toEqual(['m-1', 'a-1:call-1'])
		expect(store.threadItems[1].pending).toBe(true)
		expect(store.liveItems).toHaveLength(0)
	})

	it('places the rows an itemless rotation seeds on thread_changed — the summary lands with its boundary', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:5',
				events: [
					{
						kind: 'thread_changed',
						itemId: 'run-2',
						threadId: 't-2',
						pos: 5,
						batchEnd: true,
						divider: {
							id: 'd-1',
							role: 'divider',
							content: 'Compacted'
						},
						rows: [{ id: 'sum-1', role: 'assistant', content: 'auto summary' }]
					}
				]
			}
		})
		// The seeded summary renders below the boundary it opened —
		// without this placement a live client sees only the divider
		// until a full reload.
		expect(store.threadItems.map((m) => m.id)).toEqual(['m-1', 'd-1', 'sum-1'])
		expect(store.threadItems[2]?.content).toBe('auto summary')
	})
})

describe('createConversation conversation_refresh', () => {
	function refresh(
		threadId: string,
		rows: Array<
			Partial<ThreadMessage> & { id: string; role: string; content: string }
		>,
		nextCursor: string | null
	) {
		return {
			kind: 'conversation_refresh',
			itemId: 'run-1',
			threadId,
			pos: 7,
			batchEnd: true,
			page: {
				threadId,
				items: rows.map((r) => ({
					createdAt: '2026-11-21T00:00:00.000Z',
					...r
				})),
				nextCursor
			}
		}
	}

	it('replaces the projection and its cursor while the live tail survives', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], 'c-1')
		})
		// The active run streams on below whatever the display caches.
		captured.onEvent.at(-1)?.({
			type: 'message_chunk',
			data: { id: 'live-1', delta: 'streaming answer', seq: 1 }
		})
		expect(store.liveItems.map((m) => m.content)).toEqual(['streaming answer'])

		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:7',
				events: [
					refresh(
						't-2',
						[
							{ id: 'd-1', role: 'divider', content: 'Compacted' },
							{ id: 'sum-1', role: 'assistant', content: 'the summary' },
							{ id: 'ref-1', role: 'user', content: 'the prompt' }
						],
						'c-2'
					)
				]
			}
		})

		expect(store.threadItems.map((m) => m.id)).toEqual([
			'd-1',
			'sum-1',
			'ref-1'
		])
		expect(store.historyCursor).toBe('c-2')
		// The refresh never touches the live tail: only sync_ready
		// replaces it.
		expect(store.liveItems.map((m) => m.content)).toEqual(['streaming answer'])
	})

	it('discards an in-flight older page that straddles the refresh', async () => {
		let release: (() => void) | undefined
		captured.get.mockImplementationOnce(() => ({
			json: async () => {
				await new Promise<void>((resolve) => {
					release = resolve
				})
				return page('t-1', [item('old-1', 'stale page')], 'c-0')
			}
		}))
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], 'c-1')
		})
		const pending = store.loadMore()
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:7',
				events: [refresh('t-2', [item('n-1', 'fresh')], 'c-2')]
			}
		})
		release?.()
		await pending
		expect(store.threadItems.map((m) => m.content)).toEqual(['fresh'])
		expect(store.historyCursor).toBe('c-2')
	})

	it('applies repeated refreshes last-wins in arrival order', () => {
		const store = createConversation('a', { thread: null })
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:7',
				events: [refresh('t-2', [item('a-1', 'first')], null)]
			}
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:8',
				events: [refresh('t-3', [item('b-1', 'second')], null)]
			}
		})
		expect(store.threadItems.map((m) => m.content)).toEqual(['second'])
	})

	it('drops the event when the page is malformed and keeps the view unchanged', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], 'c-1')
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:7',
				events: [
					{
						kind: 'conversation_refresh',
						itemId: 'run-1',
						threadId: 't-2',
						pos: 7,
						batchEnd: true,
						page: { threadId: 't-2', items: 'not-an-array' }
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.id)).toEqual(['m-1'])
		expect(store.historyCursor).toBe('c-1')
	})
})

describe('createConversation queue and edit state', () => {
	const idleLane = {
		active: false,
		working: false,
		compacting: false,
		reasoning: false,
		model: ''
	}
	const queued: QueueItem = {
		id: 'q-1',
		content: 'fix parser',
		kind: 'prompt',
		status: 'queued'
	}
	const paused: QueueItem = {
		id: 'q-2',
		content: '/compact',
		kind: 'compact',
		status: 'paused',
		pause_reason: 'model failed',
		model: { id: 'm1', provider_id: 'p1' }
	}

	it('projects queue items and held and restores the prefix user row', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'sync_ready',
			data: {
				cursor: 'v1:h:9',
				queue: { items: [queued, paused], held: true },
				lane: idleLane,
				prefix: {
					item_id: 'q-1',
					user_message_id: 'u-1',
					content: 'fix parser',
					text: 'par',
					last_seq: 1
				}
			}
		})

		expect(store.queueItems).toEqual([queued, paused])
		expect(store.queueHeld).toBe(true)
		expect(store.queueLen()).toBe(2)
		expect(store.liveItems.find((m) => m.id === 'u-1')).toMatchObject({
			role: 'user',
			content: 'fix parser'
		})
		expect(store.liveItems.find((m) => m.id === 'q-1')).toMatchObject({
			role: 'assistant',
			content: 'par'
		})
	})

	it('restores no user row when the prefix omits its prompt fields', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'sync_ready',
			data: {
				cursor: 'v1:h:10',
				queue: { items: [], held: false },
				lane: idleLane,
				prefix: { item_id: 'run-2', text: '', last_seq: 0 }
			}
		})

		expect(store.queueItems).toEqual([])
		expect(store.queueHeld).toBe(false)
		expect(store.queueLen()).toBe(0)
		expect(store.liveItems).toEqual([])
	})

	it('projects queue_state item status, pause reason, and model', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [paused, queued], held: true }
		})

		expect(store.queueItems).toEqual([paused, queued])
		expect(store.queueHeld).toBe(true)
		expect(store.queueLen()).toBe(2)
		expect(store.queueItems[0]).toMatchObject({
			status: 'paused',
			pause_reason: 'model failed',
			model: { id: 'm1', provider_id: 'p1' }
		})
		expect(store.queueItems[1].model).toBeUndefined()
	})

	it('beginEdit sends editBegin and returns the snapshot item as editing', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})

		const result = await store.beginEdit('q-1')

		expect(captured.editBegin).toHaveBeenCalledWith('q-1')
		expect(result).toEqual(editing)
		expect(store.editingItemId).toBe('q-1')
		expect(store.pendingItemIds).toEqual([])
	})

	it('submitEdit sends editUpdate and clears editing on accepted', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		captured.editUpdate.mockReset()
		captured.editUpdate.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')

		const op = await store.submitEdit('edited text', {
			id: 'm1',
			providerId: 'p1'
		})

		expect(captured.editUpdate).toHaveBeenCalledWith('q-1', 'edited text', {
			id: 'm1',
			providerId: 'p1'
		})
		expect(op).toEqual({ accepted: true, itemId: 'q-1' })
		expect(store.editingItemId).toBeNull()
		expect(store.pendingItemIds).toEqual([])
	})

	it('begins editing only from a paused snapshot and clears when requeued or removed', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		expect(await store.beginEdit('q-1')).toEqual(editing)
		expect(store.editingItemId).toBe('q-1')

		// A snapshot showing the entry queued again ends editing.
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [queued], held: false }
		})
		expect(store.editingItemId).toBeNull()

		// A queued local snapshot is not an edit session; an accepted ack
		// alone cannot latch editing onto a non-paused item.
		expect(await store.beginEdit('q-1')).toBeNull()
		expect(store.editingItemId).toBeNull()

		// A paused snapshot plus accepted ack starts editing; removal clears it.
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')
		expect(store.editingItemId).toBe('q-1')
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [], held: false }
		})
		expect(store.editingItemId).toBeNull()

		// An authoritative sync snapshot that is queued clears the session too.
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')
		captured.onEvent.at(-1)?.({
			type: 'sync_ready',
			data: {
				cursor: 'v1:h:2',
				queue: { items: [queued], held: false },
				lane: idleLane
			}
		})
		expect(store.editingItemId).toBeNull()
	})

	it('beginEdit reads the paused snapshot content and model after a superseding snapshot', async () => {
		captured.editBegin.mockReset()
		const ack = Promise.withResolvers<QueueOperation>()
		captured.editBegin.mockImplementationOnce(() => ack.promise)
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [queued], held: false }
		})
		const pending = store.beginEdit('q-1')
		const updated: QueueItem = {
			...queued,
			content: 'new content',
			status: 'paused',
			pause_reason: 'editing',
			model: { id: 'm2', provider_id: 'p2' }
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [updated], held: false }
		})
		ack.resolve({ accepted: true, itemId: 'q-1' })

		expect(await pending).toEqual(updated)
		expect(store.editingItemId).toBe('q-1')
	})

	it('beginEdit leaves editing unset when a requeue snapshot supersedes its pause', async () => {
		captured.editBegin.mockReset()
		const ack = Promise.withResolvers<QueueOperation>()
		captured.editBegin.mockImplementationOnce(() => ack.promise)
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		const pending = store.beginEdit('q-1')
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [queued], held: false }
		})
		ack.resolve({ accepted: true, itemId: 'q-1' })

		expect(await pending).toBeNull()
		expect(store.editingItemId).toBeNull()
	})

	it('beginEdit clears an existing session when a requeue snapshot supersedes its retry', async () => {
		captured.editBegin.mockReset()
		const ack = Promise.withResolvers<QueueOperation>()
		captured.editBegin
			.mockResolvedValueOnce({ accepted: true, itemId: 'q-1' })
			.mockImplementationOnce(() => ack.promise)
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')
		expect(store.editingItemId).toBe('q-1')

		const pending = store.beginEdit('q-1')
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [queued], held: false }
		})
		ack.resolve({ accepted: true, itemId: 'q-1' })

		expect(await pending).toBeNull()
		expect(store.editingItemId).toBeNull()
	})

	it('submitEdit keeps editing when the gateway reports the target is gone or not paused', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		captured.editUpdate.mockReset()
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')

		for (const error of ['item is not paused', 'item is not in this queue']) {
			captured.editUpdate.mockResolvedValueOnce({
				accepted: false,
				error
			})
			const op = await store.submitEdit('edited', null)
			expect(op).toEqual({ accepted: false, error })
			expect(store.editingItemId).toBe('q-1')
			expect(store.pendingItemIds).toEqual([])
		}
	})

	it('submitEdit keeps a newer edit session when an older update settles', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValueOnce({ accepted: true, itemId: 'q-1' })
		captured.editBegin.mockResolvedValueOnce({ accepted: true, itemId: 'q-2' })
		const editUpdateGate = Promise.withResolvers<QueueOperation>()
		captured.editUpdate.mockReset()
		captured.editUpdate.mockImplementationOnce(() => editUpdateGate.promise)
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editingA: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		const editingB: QueueItem = {
			...paused,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editingA, editingB], held: false }
		})
		await store.beginEdit('q-1')

		const pending = store.submitEdit('edited q-1', null)
		const result = await store.beginEdit('q-2')
		expect(result).toEqual(editingB)
		expect(store.editingItemId).toBe('q-2')

		editUpdateGate.resolve({ accepted: true, itemId: 'q-1' })
		await pending
		expect(store.editingItemId).toBe('q-2')
		expect(store.pendingItemIds).toEqual([])
	})

	it('submitEdit tracks the pending item and clears editing when unconfirmed', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		let settle!: (op: QueueOperation) => void
		captured.editUpdate.mockReset()
		captured.editUpdate.mockImplementationOnce(
			() =>
				new Promise<QueueOperation>((resolve) => {
					settle = resolve
				})
		)
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')

		const pending = store.submitEdit('edited text', null)
		expect(store.pendingItemIds).toContain('q-1')
		settle({
			accepted: false,
			error: 'unconfirmed: the gateway did not answer in time',
			unconfirmed: true
		})
		await expect(pending).resolves.toMatchObject({ unconfirmed: true })
		expect(store.editingItemId).toBeNull()
		expect(store.pendingItemIds).toEqual([])
	})

	it('submitEdit keeps editing on a rejected update', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValue({ accepted: true, itemId: 'q-1' })
		captured.editUpdate.mockReset()
		captured.editUpdate.mockResolvedValue({
			accepted: false,
			error: 'prompt is empty'
		})
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')

		const op = await store.submitEdit('', null)

		expect(op).toEqual({ accepted: false, error: 'prompt is empty' })
		expect(store.editingItemId).toBe('q-1')
		expect(store.pendingItemIds).toEqual([])
	})

	it('rejects overlapping same-item mutations without clearing pending state', async () => {
		captured.editBegin.mockReset()
		captured.editBegin.mockResolvedValueOnce({ accepted: true, itemId: 'q-1' })
		const editBeginGate = Promise.withResolvers<QueueOperation>()
		captured.editBegin.mockImplementationOnce(() => editBeginGate.promise)
		captured.editUpdate.mockReset()
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		const editing: QueueItem = {
			...queued,
			status: 'paused',
			pause_reason: 'editing'
		}
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: { items: [editing], held: false }
		})
		await store.beginEdit('q-1')

		const reopening = store.beginEdit('q-1')
		expect(store.pendingItemIds).toContain('q-1')
		const overlapping = await store.submitEdit('edited', null)
		expect(overlapping).toEqual({
			accepted: false,
			error: 'a mutation for this item is already in flight'
		})
		expect(captured.editUpdate).not.toHaveBeenCalled()
		expect(store.pendingItemIds).toContain('q-1')

		editBeginGate.resolve({ accepted: true, itemId: 'q-1' })
		await reopening
		expect(store.pendingItemIds).toEqual([])
	})

	it('sendNow passes only the item id and tracks the pending item', async () => {
		let settle!: (op: QueueOperation) => void
		captured.sendNow.mockReset()
		captured.sendNow.mockImplementationOnce(
			() =>
				new Promise<QueueOperation>((resolve) => {
					settle = resolve
				})
		)
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})

		const pending = store.sendNow('q-2')
		expect(captured.sendNow.mock.calls[0]).toEqual(['q-2'])
		expect(store.pendingItemIds).toContain('q-2')
		settle({ accepted: true, itemId: 'q-2' })
		await pending
		expect(store.pendingItemIds).toEqual([])
	})

	it('tracks a minted prompt item pending until its queue_result settles', async () => {
		const promptGate = Promise.withResolvers<QueueOperation>()
		captured.sendPrompt.mockReset()
		captured.sendPrompt.mockImplementationOnce(() => promptGate.promise)
		const store = createConversation('a', {
			thread: page('t-1', [], null)
		})

		const pending = store.sendPrompt('hello', null)
		expect(captured.sendPrompt).toHaveBeenCalledTimes(1)
		const [content, selection, itemId] = captured.sendPrompt.mock.calls[0]
		expect(content).toBe('hello')
		expect(selection).toBeNull()
		expect(itemId).toEqual(expect.any(String))
		expect(store.pendingItemIds).toEqual([itemId])

		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: {
				items: [{ ...queued, id: itemId as string, content: 'hello' }],
				held: false
			}
		})
		expect(store.pendingItemIds).toContain(itemId)

		promptGate.resolve({ accepted: true, itemId: itemId as string })
		await expect(pending).resolves.toMatchObject({
			accepted: true,
			itemId
		})
		expect(store.pendingItemIds).toEqual([])
	})
})

describe('transient failure retry', () => {
	it('clears a paused item’s transient error bubble when it restarts', () => {
		const store = createConversation('a', {
			thread: page('t-1', [], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'error',
			data: {
				message: 'model unavailable',
				run_id: 'q-1'
			}
		})
		expect(store.liveItems).toHaveLength(1)

		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:1',
				events: [
					{
						kind: 'item_started',
						itemId: 'q-1',
						threadId: 't-1',
						rows: [item('u-1', 'edited prompt')],
						pos: 1,
						batchEnd: true
					}
				]
			}
		})

		expect(store.liveItems).toEqual([])
		expect(store.threadItems.map((m) => m.id)).toEqual(['u-1'])
	})

	it('does not freeze a transient error across a thread switch before retry', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'before')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'error',
			data: {
				message: 'model unavailable',
				run_id: 'q-1'
			}
		})
		expect(store.liveItems).toHaveLength(1)

		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:1',
				events: [
					{
						kind: 'thread_changed',
						itemId: 'q-1',
						threadId: 't-2',
						pos: 1,
						batchEnd: true,
						divider: {
							id: 'd-1',
							role: 'divider',
							content: 'Compacted'
						}
					}
				]
			}
		})
		expect(store.liveItems).toEqual([])
		expect(store.threadItems.some((m) => m.role === 'error')).toBe(false)

		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:2',
				events: [
					{
						kind: 'item_started',
						itemId: 'q-1',
						threadId: 't-2',
						rows: [item('u-1', 'retried prompt')],
						pos: 2,
						batchEnd: true
					}
				]
			}
		})

		expect(store.threadItems.some((m) => m.role === 'error')).toBe(false)
		expect(store.threadItems.map((m) => m.id)).toEqual(['m-1', 'd-1', 'u-1'])
	})
})

describe('createConversation running tasks', () => {
	const started = {
		type: 'subagent_task_started' as const,
		data: {
			task_id: 'task-1',
			kind: 'subagent',
			subagent_name: 'Researcher',
			initial_prompt: 'compare providers',
			model: 'child-model'
		}
	}

	it('tracks running tasks from task events', () => {
		const store = createConversation('a', { thread: page('t-1', [], null) })
		captured.onEvent.at(-1)?.(started)
		captured.onEvent.at(-1)?.(started)
		expect(store.runningTasks).toEqual([
			{
				taskId: 'task-1',
				kind: 'subagent',
				subagentName: 'Researcher',
				initialPrompt: 'compare providers',
				model: 'child-model'
			}
		])
		captured.onEvent.at(-1)?.({
			type: 'subagent_task_ended',
			data: { task_id: 'task-1', kind: 'subagent' }
		})
		expect(store.runningTasks).toEqual([])
	})

	it('re-adds a task when a follow-up run starts', () => {
		const store = createConversation('a', { thread: page('t-1', [], null) })
		captured.onEvent.at(-1)?.(started)
		captured.onEvent.at(-1)?.({
			type: 'subagent_task_ended',
			data: { task_id: 'task-1', kind: 'subagent' }
		})
		expect(store.runningTasks).toEqual([])
		captured.onEvent.at(-1)?.(started)
		expect(store.runningTasks).toEqual([
			{
				taskId: 'task-1',
				kind: 'subagent',
				subagentName: 'Researcher',
				initialPrompt: 'compare providers',
				model: 'child-model'
			}
		])
	})

	it('closes the Stop drawer when the last running task ends', () => {
		const store = createConversation('a', { thread: page('t-1', [], null) })
		captured.onEvent.at(-1)?.(started)
		store.interrupt()
		expect(store.stopDrawerOpen).toBe(true)

		captured.onEvent.at(-1)?.({
			type: 'subagent_task_ended',
			data: { task_id: 'task-1', kind: 'subagent' }
		})
		expect(store.stopDrawerOpen).toBe(false)

		captured.onEvent.at(-1)?.({
			type: 'subagent_task_started',
			data: { ...started.data, task_id: 'task-2' }
		})
		expect(
			store.stopDrawerOpen,
			'a new task does not revive the old drawer'
		).toBe(false)
		store.dispose()
	})

	it('clears running tasks when the socket is not live', () => {
		const store = createConversation('a', { thread: page('t-1', [], null) })
		captured.onEvent.at(-1)?.(started)
		store.interrupt()
		expect(store.stopDrawerOpen).toBe(true)
		captured.onState.at(-1)?.('reconnecting')
		expect(store.runningTasks).toEqual([])
		expect(store.stopDrawerOpen).toBe(false)
		store.dispose()
	})

	it('stops one task', () => {
		captured.sendStopSubagent.mockReset()
		const store = createConversation('a', { thread: page('t-1', [], null) })
		store.stopTask('task-1')
		expect(captured.sendStopSubagent).toHaveBeenCalledWith('task-1')
	})

	it('hides host items from the queue list', () => {
		const store = createConversation('a', { thread: page('t-1', [], null) })
		captured.onEvent.at(-1)?.({
			type: 'queue_state',
			data: {
				items: [
					{
						id: 'q-host',
						content: 'subagent results: Researcher',
						kind: 'host',
						status: 'queued'
					},
					{ id: 'q-1', content: 'fix parser', kind: 'prompt', status: 'queued' }
				],
				held: false
			}
		})
		expect(store.queueItems.map((it) => it.id)).toEqual(['q-1'])
	})

	it('opens the Stop drawer only while tasks run', () => {
		captured.sendStopSubagent.mockReset()
		const store = createConversation('a', { thread: page('t-1', [], null) })
		store.interrupt()
		expect(store.stopDrawerOpen).toBe(false)

		captured.onEvent.at(-1)?.(started)
		captured.onEvent.at(-1)?.({
			type: 'subagent_task_started',
			data: {
				...started.data,
				task_id: 'task-2',
				subagent_name: 'Librarian'
			}
		})
		store.interrupt()
		expect(store.stopDrawerOpen).toBe(true)
		store.stopAllTasks()
		expect(captured.sendStopSubagent.mock.calls).toEqual([
			['task-1'],
			['task-2']
		])
		expect(store.stopDrawerOpen).toBe(false)
		store.dispose()
	})

	it('mints no cancelled notice for a host item, while prompts keep theirs', () => {
		const store = createConversation('a', {
			thread: page('t-1', [item('m-1', 'existing')], null)
		})
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:20',
				events: [
					{
						kind: 'item_finished',
						itemId: 'q-host',
						itemKind: 'host',
						outcome: 'cancelled',
						reason: 'no subagent results to deliver',
						pos: 20,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.content)).toEqual(['existing'])
		captured.onEvent.at(-1)?.({
			type: 'lifecycle',
			data: {
				cursor: 'v1:h:21',
				events: [
					{
						kind: 'item_finished',
						itemId: 'q-1',
						itemKind: 'prompt',
						outcome: 'cancelled',
						reason: 'service_restart',
						content: 'queued words',
						pos: 21,
						batchEnd: true
					}
				]
			}
		})
		expect(store.threadItems.map((m) => m.content)).toEqual([
			'existing',
			'cancelled (service_restart): queued words'
		])
		store.dispose()
	})
})
