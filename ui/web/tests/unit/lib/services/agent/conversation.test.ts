import { describe, expect, it, vi } from 'vitest'
import type { AgentSocketEvent, AgentSocketState } from '#lib/services/agent/ws'
import type { ThreadMessage } from '#lib/types/agent'

// The store's socket is a recording fake; the thread fetch is gated so a
// loadMore can straddle a newer snapshot — the race the epoch guard
// closes.

const captured = vi.hoisted(() => ({
	onEvent: [] as ((event: AgentSocketEvent) => void)[],
	get: vi.fn()
}))

vi.mock('#lib/services/agent/ws', () => ({
	createAgentSocket: vi.fn(
		(
			_agentId: string,
			onEvent: (event: AgentSocketEvent) => void,
			_onState: (state: AgentSocketState) => void
		) => {
			captured.onEvent.push(onEvent)
			return {
				sendPrompt: vi.fn(),
				sendNow: vi.fn(),
				sendInterrupt: vi.fn(),
				close: vi.fn()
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
				queue: { items: [], paused: false },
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
				queue: { items: [], paused: false },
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
