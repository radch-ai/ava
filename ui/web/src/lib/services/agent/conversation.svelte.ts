/**
 * Conversation state: the whole projection one agent's surface
 * renders — stored thread segments, the live tail, the queue, the
 * lane, and the socket that feeds them. A surface owns one store per
 * agent and replaces it whole on switch, so no projection field is
 * ever reset by hand.
 */

import type { ModelSelection } from '#lib/models'
import type { RunningSubagent, ThreadItem } from '#lib/types/agent'
import type {
	LaneStatus,
	QueueItem,
	QueueStateEvent,
	SyncReadyEvent
} from '#lib/types/gen/wstypes.gen'
import { parseLifecycleEvent, type ValidatedLifecycleEvent } from './lifecycle'
import { createLiveRuns } from './live-run.svelte'
import {
	type AgentThread,
	getAgentThread,
	parseAgentThread,
	threadRowKey
} from './thread'
import {
	type AgentSocketEvent,
	type AgentSocketState,
	createAgentSocket,
	type QueueOperation
} from './ws'

/** How long the Stop drawer stays out after Stop: long enough to
 * notice and press Stop them, then it slides back. */
const STOP_DRAWER_MS = 6000

/** One thread's rows, oldest first; a divider row at the head names
 * the boundary the thread starts below, when it has one. */
interface ThreadSegment {
	threadId: string
	items: ThreadItem[]
}

/** The first authoritative page — the page load's — plus its error
 * banner when the load failed. */
export interface ConversationSeed {
	thread: AgentThread | null
	threadError?: string | null
}

/** Creates the conversation store for one agent, seeded from its
 * first authoritative page. */
export function createConversation(agentId: string, seed: ConversationSeed) {
	// The display is a chain of thread segments, oldest first. Order is
	// arrival order, never a timestamp comparison: a thread's created_at
	// is DB wall-clock with no strict-order guarantee, so it cannot say
	// which boundary came first.
	let segments = $state<ThreadSegment[]>([])
	// The oldest-loaded continuation. Seeded from the first page and
	// written by Load more only: a refresh must never move the reader's
	// pagination depth, nor turn an exhausted cursor back into one.
	let historyCursor = $state<string | null>(null)

	let threadError = $state<string | null | undefined>(undefined)
	let isLoadingMore = $state(false)
	let loadMoreError = $state<string | null>(null)
	// Snapshot generation: applySnapshot replaces the projection
	// wholesale, so an in-flight loadMore that started against an older
	// one must not merge its page or touch the cursor when it lands.
	let snapshotEpoch = 0

	// The socket exists from creation: connecting is the first state,
	// and a live one is only ever declared by sync_ready.
	let socketState = $state<AgentSocketState>('connecting')
	// The lane's last broadcast, verbatim; the strip derives its queue
	// count from the queue projection below.
	let laneStatus = $state<LaneStatus | null>(null)
	const liveRuns = createLiveRuns()
	// The gateway-owned queue projection: full-replacement snapshots
	// only — the surface never schedules or mutates the queue itself.
	let queueItems = $state<QueueItem[]>([])
	let queueHeld = $state(false)
	// Item ids with a mutation in flight; only those rows' controls disable.
	let pendingItemIds = $state<string[]>([])
	// The queue item whose edit the composer owns; set by an accepted
	// edit_begin from the paused snapshot and cleared by an accepted or
	// unconfirmed update, or when a snapshot shows it no longer paused.
	let editingItemId = $state<string | null>(null)
	// The running pill's live children, from subagent_task_started /
	// subagent_task_ended events; after a reconnect the sync backlog
	// re-sends what still runs.
	let runningSubagents = $state<RunningSubagent[]>([])
	// True while the Stop drawer is out: set by interrupt() when children
	// are still running; closed by its timer, stop-all, or losing sync.
	let stopDrawerOpen = $state(false)
	let stopDrawerTimer: ReturnType<typeof setTimeout> | undefined

	function closeStopDrawer() {
		if (stopDrawerTimer !== undefined) {
			clearTimeout(stopDrawerTimer)
			stopDrawerTimer = undefined
		}
		stopDrawerOpen = false
	}

	function armStopDrawerTimer() {
		if (stopDrawerTimer !== undefined) clearTimeout(stopDrawerTimer)
		stopDrawerTimer = setTimeout(() => {
			stopDrawerTimer = undefined
			stopDrawerOpen = false
		}, STOP_DRAWER_MS)
	}

	// Incremented only when an active edit session is lost externally
	// (queued again, removed, or superseded); submit completion never
	// bumps it so the page keeps text typed while the update was in flight.
	let editLostVersion = $state(0)

	/** Waiting rows: every queued or paused entry still in the list. */
	function queueLen() {
		return queueItems.length
	}

	/** Clears an externally lost edit session and marks the loss. */
	function loseEditing() {
		if (editingItemId === null) return
		editingItemId = null
		editLostVersion += 1
	}

	/** Reconciles edit mode with a snapshot once no mutation for the
	 * editing item is in flight; its own queued update snapshot is not a
	 * loss. */
	function reconcileEditing() {
		if (editingItemId === null || pendingItemIds.includes(editingItemId)) {
			return
		}
		const editing = queueItems.find((it) => it.id === editingItemId)
		if (editing?.status !== 'paused') {
			loseEditing()
		}
	}

	/** Applies one authoritative queue snapshot. The projection is a full
	 * replacement: the gateway's waiting list and hold are the queue's
	 * whole truth. A snapshot clears edit state when the entry is gone or
	 * no longer paused; edit_begin snapshots precede their acknowledgement
	 * on the same connection. */
	function applyQueueState(q: QueueStateEvent) {
		// Host items are the gateway's host-started runs carrying subagent
		// results: they are not user work, so the waiting list hides them.
		queueItems = q.items.filter((it) => it.kind !== 'host')
		queueHeld = q.held
		reconcileEditing()
	}

	function markPending(itemId: string) {
		if (!pendingItemIds.includes(itemId)) {
			pendingItemIds = [...pendingItemIds, itemId]
		}
	}

	function clearPending(itemId: string) {
		pendingItemIds = pendingItemIds.filter((id) => id !== itemId)
	}

	/** Seeds the display from one authoritative page — the page load's or
	 * a synchronization snapshot's. Replaces every cached segment and
	 * restarts pagination from the active thread; older history stays
	 * loadable. */
	function applySnapshot(page: AgentThread | null | undefined) {
		snapshotEpoch++
		segments = page ? [{ threadId: page.threadId, items: page.items }] : []
		historyCursor = page?.nextCursor ?? null
		// A committed baseline answers the conversation: a failed page load
		// never leaves its banner over live content.
		threadError = null
	}

	applySnapshot(seed.thread)
	// The seed's banner answers the page load — after the snapshot,
	// so the clear above cannot wipe it.
	threadError = seed.threadError

	/** Places committed rows in the segment of the thread they belong to,
	 * replacing matching keys in place so a call-anchored tool item keeps
	 * its position when its result arrives; unseen rows append at the
	 * bottom. A thread the display has not seen appends as its own
	 * segment — its boundary, if it has one, arrives as a thread_changed
	 * event, never as a guess. Hidden assistant structure rows never
	 * place. */
	function placeStoredRows(threadId: string, rows: ThreadItem[]) {
		const visible = rows.filter(
			(m) => m.role !== 'assistant' || m.content !== ''
		)
		if (visible.length === 0) return
		const target = segments.find((s) => s.threadId === threadId)
		if (target) {
			const byKey = new Map(visible.map((m) => [threadRowKey(m), m]))
			const placed = new Set<string>()
			const items = target.items.map((item) => {
				const key = threadRowKey(item)
				const replacement = byKey.get(key)
				if (replacement && !placed.has(key)) {
					placed.add(key)
					return replacement
				}
				return item
			})
			for (const item of visible) {
				const key = threadRowKey(item)
				if (placed.has(key)) continue
				placed.add(key)
				items.push(item)
			}
			target.items = items
			segments = [...segments]
			return
		}
		segments = [...segments, { threadId, items: visible }]
	}

	/** Patches the newest stored tool item of runId carrying callId in
	 * place. Returns false when that run has no committed call item yet. */
	function patchToolByCallID(
		callId: string,
		runId: string,
		patch: (row: ThreadItem) => ThreadItem
	): boolean {
		if (callId === '' || runId === '') return false
		for (let s = segments.length - 1; s >= 0; s--) {
			const segment = segments[s]
			for (let i = segment.items.length - 1; i >= 0; i--) {
				const row = segment.items[i]
				if (
					row.role !== 'tool' ||
					row.runId !== runId ||
					row.tool?.callId !== callId
				) {
					continue
				}
				const items = [...segment.items]
				items[i] = patch(row)
				segments = segments.map((seg, idx) =>
					idx === s ? { ...seg, items } : seg
				)
				return true
			}
		}
		return false
	}

	/** Clears the in-flight pulse from committed tool items of one
	 * settled run: a call with no result stays as the missing-result item.
	 * Other runs' pending items are untouched. */
	function clearPendingTools(itemId: string) {
		let changed = false
		const nextSegments = segments.map((segment) => {
			let segChanged = false
			const items = segment.items.map((row) => {
				if (row.role !== 'tool' || row.runId !== itemId || !row.pending) {
					return row
				}
				segChanged = true
				const next = { ...row }
				delete next.pending
				return next
			})
			if (!segChanged) return segment
			changed = true
			return { ...segment, items }
		})
		if (changed) segments = nextSegments
	}

	/** Reduces one batch of committed events, live or replayed. Each event
	 * carries the server identity of every row it commits, so the display
	 * never infers a thread or a row id from whichever run is followed. */
	function applyLifecycleEvents(raw: unknown[]) {
		for (const payload of raw) {
			const event = parseLifecycleEvent(payload)
			if (event) {
				handleLifecycleEvent(event)
			}
		}
	}

	function handleLifecycleEvent(event: ValidatedLifecycleEvent) {
		switch (event.kind) {
			case 'item_started': {
				// A prompt's user row is committed with its start: it belongs
				// to the stored display immediately, and the live tail holds
				// only the answer being streamed.
				liveRuns.clearErrors(event.itemId)
				placeStoredRows(event.threadId, event.rows ?? [])
				break
			}
			case 'tool_started': {
				const callId = event.callId ?? ''
				const marked = patchToolByCallID(callId, event.itemId, (row) => ({
					...row,
					pending: true
				}))
				if (!marked) {
					// Journal-less/fallback mode: no committed call item yet,
					// so the live tail carries the invocation line.
					liveRuns.beginTool({
						invocationId: event.invocationId,
						runId: event.itemId,
						callId,
						name: event.toolName ?? '',
						args: event.toolArgs ?? ''
					})
				}
				break
			}
			case 'tool_finished': {
				if (event.rows?.length && event.threadId) {
					// The outcome updates the committed call item in place;
					// any fallback live line retires.
					placeStoredRows(event.threadId, event.rows)
					liveRuns.retireTool(event.invocationId)
					break
				}
				// Journal-less mode: the live line carries the outcome.
				liveRuns.finishTool(
					event.invocationId,
					event.toolResult ?? '',
					event.toolError ?? null
				)
				break
			}
			case 'message_committed': {
				// A mid-run turn's rows are committed: they enter the
				// stored display, and the turn's streamed copy retires —
				// the next turn's first chunk recreates the row.
				placeStoredRows(event.threadId, event.rows ?? [])
				liveRuns.settleRun(event.itemId, [], [])
				break
			}
			case 'item_finished': {
				clearPendingTools(event.itemId)
				if (event.outcome === 'cancelled') {
					// A host item — a subagent report's carrier — is invisible
					// to the user: its quiet retirement mints no notice.
					if (event.itemKind === 'host') break
					// A cancellation mints no transcript row, so the notice is
					// display-only: it names the submission that never ran,
					// lands in the newest displayed thread, and replays once
					// per item under its own stable id.
					const into = segments.at(-1)?.threadId
					if (into) {
						placeStoredRows(into, [
							{
								id: `cancelled-${event.itemId}`,
								role: 'error',
								content: `cancelled (${event.reason ?? 'unknown'}): ${event.content ?? ''}`
							}
						])
					}
					break
				}
				// The terminal rows are committed: they replace the item's
				// live copies, and the tail drops what the stored display now
				// carries. No refetch — the rows ride the event.
				const rows = event.rows ?? []
				if (event.threadId) {
					placeStoredRows(event.threadId, rows)
				}
				liveRuns.settleRun(
					event.itemId,
					rows.filter((m) => m.role === 'user').map((m) => m.id),
					rows.filter((m) => m.role === 'error').map((m) => m.id)
				)
				break
			}
			case 'thread_changed': {
				// The durable switch committed: the boundary takes its place at
				// the bottom of the display, and the live tail's rows freeze
				// into the thread they ran in — above it. Commands are
				// serialized behind the run in progress, so every live
				// row predates this boundary.
				// Nothing displayed yet: the first page supplies its own
				// boundary.
				if (segments.length === 0) return
				const last = segments[segments.length - 1]
				// A replayed event: the boundary is already in place.
				if (last.threadId === event.threadId) return
				const known = new Set(last.items.map(threadRowKey))
				const frozen = liveRuns.takeRows().filter((m) => {
					const key = threadRowKey(m)
					if (known.has(key)) return false
					known.add(key)
					return true
				})
				segments = [
					...segments.slice(0, -1),
					{ ...last, items: [...last.items, ...frozen] },
					{
						threadId: event.threadId,
						items: [
							event.divider ?? {
								id: event.threadId,
								role: 'divider',
								content: 'New session'
							}
						]
					}
				]
				// An itemless rotation (the pre-prompt automation) seeds
				// the successor's summary on this event — no
				// item_finished ever carries it — so the stored rows
				// land with the boundary they opened.
				placeStoredRows(event.threadId, event.rows ?? [])
				break
			}
			case 'conversation_refresh': {
				// A committed mid-loop rotation: the authoritative page
				// replaces the cached projection and its pagination
				// cursor wholesale. Only sync_ready replaces the live
				// tail — the active run's continuation must survive
				// the refresh below the replaced segments.
				applySnapshot(event.page)
				break
			}
		}
	}

	/** Applies the synchronization hand-off: the authoritative runtime
	 * state replaces the queue projection and the live tail wholesale, so
	 * nothing from a previous connection survives as pending work. */
	function handleSyncReady(data: SyncReadyEvent) {
		pendingItemIds = []
		applyQueueState(data.queue)
		laneStatus = data.lane
		const prefix = data.prefix
		if (!prefix) {
			liveRuns.replaceWith(undefined)
		} else {
			const userID = prefix.user_message_id
			const liveUserID =
				userID &&
				!segments.some((segment) =>
					segment.items.some((m) => m.id === userID && m.role === 'user')
				)
					? userID
					: null
			liveRuns.replaceWith({
				itemId: prefix.item_id,
				userRow: liveUserID
					? {
							id: liveUserID,
							content: prefix.content ?? ''
						}
					: undefined,
				text: prefix.text
			})
			for (const inv of prefix.invocations ?? []) {
				const callId = inv.call_id ?? ''
				const patched = patchToolByCallID(callId, prefix.item_id, (row) => ({
					...row,
					pending: inv.pending,
					tool: row.tool
						? {
								...row.tool,
								result: inv.result || row.tool.result,
								error: inv.error || row.tool.error
							}
						: row.tool
				}))
				if (patched) {
					continue
				}
				liveRuns.beginTool({
					invocationId: inv.invocation_id,
					runId: prefix.item_id,
					callId,
					name: inv.name,
					args: inv.args
				})
				if (!inv.pending) {
					liveRuns.finishTool(
						inv.invocation_id,
						inv.result ?? '',
						inv.error ?? null
					)
				}
			}
		}
		// The hand-off rebuilt the tail wholesale, so the transient
		// markers it replaced away are gone with it — and the gateway
		// broadcasts lane_status on change only, so no frame follows
		// to restore them. The snapshot re-feeds the lane's own
		// signals: mid-reasoning or mid-compaction reconnects
		// rehydrate their pulse rows.
		liveRuns.applyEvent({ type: 'lane_status', data: data.lane })
	}

	// Connection state from the socket: the handshake declares `live`
	// only once the committed conversation has been replayed. Anything
	// earlier means the strip is stale, so the lane readout clears and
	// the composer blocks submissions until readiness.
	function handleSocketState(next: AgentSocketState) {
		socketState = next
		if (next !== 'live') {
			laneStatus = null
			// The sync backlog restores what still runs once the handshake
			// completes; until then nothing is known to be running.
			runningSubagents = []
			closeStopDrawer()
		}
	}

	function handleSocketEvent(event: AgentSocketEvent) {
		if (event.type === 'subagent_task_started') {
			const run: RunningSubagent = {
				executionId: event.data.execution_id,
				subagentId: event.data.subagent_id,
				subagentName: event.data.subagent_name,
				initialPrompt: event.data.initial_prompt,
				model: event.data.model
			}
			runningSubagents = [
				...runningSubagents.filter((r) => r.executionId !== run.executionId),
				run
			]
			return
		}
		if (event.type === 'subagent_task_ended') {
			runningSubagents = runningSubagents.filter(
				(r) => r.executionId !== event.data.execution_id
			)
			if (runningSubagents.length === 0) {
				closeStopDrawer()
			}
			return
		}
		liveRuns.applyEvent(event)
		if (event.type === 'queue_state') {
			applyQueueState(event.data)
		}
		if (event.type === 'lane_status') {
			// A status frame can trail a fresher queue snapshot; the
			// label derives its count from the projection, so a stale
			// broadcast cannot lower it.
			laneStatus = event.data
		}
		if (event.type === 'sync_snapshot') {
			// The authoritative baseline: cached segments and pagination
			// are replaced, and replay continues from the cursor it
			// carries.
			applySnapshot(parseAgentThread(event.data.page))
		}
		if (event.type === 'sync_ready') {
			handleSyncReady(event.data)
		}
		if (event.type === 'lifecycle' || event.type === 'sync_batch') {
			// Replay and live delivery are one feed: a replayed batch is
			// reduced exactly like a live one, so a device that missed
			// frames converges on the same projection.
			applyLifecycleEvents(event.data.events ?? [])
		}
	}

	// One socket per store, opened eagerly at creation: a page
	// (re)loaded mid-run asks for lane status on connect, which joins
	// the lane and replays the streamed prefix — a lazy, first-submit
	// socket would miss that window. Reconnects happen inside.
	const socket = createAgentSocket(
		agentId,
		handleSocketEvent,
		handleSocketState
	)

	/** Prepends the next older page when the cursor still names one. */
	async function loadMore() {
		const cursor = historyCursor
		if (cursor == null || isLoadingMore) return
		const epoch = snapshotEpoch

		isLoadingMore = true
		loadMoreError = null

		try {
			const olderPage = await getAgentThread(agentId, 20, cursor)
			if (epoch !== snapshotEpoch) {
				// A newer snapshot replaced the projection while this
				// page was in flight: its segments and cursor stand.
				return
			}
			// A thread owns exactly one segment: a page for a thread the
			// display already carries merges there (older rows above it,
			// the boundary row arriving with the page that reaches its
			// start); an unknown thread's page prepends as its own.
			const existing = segments.find((s) => s.threadId === olderPage.threadId)
			if (existing) {
				const known = new Set(existing.items.map(threadRowKey))
				const above = olderPage.items.filter((m) => !known.has(threadRowKey(m)))
				const merged = { ...existing, items: [...above, ...existing.items] }
				segments = segments.map((s) => (s === existing ? merged : s))
			} else {
				segments = [
					{ threadId: olderPage.threadId, items: olderPage.items },
					...segments
				]
			}
			historyCursor = olderPage.nextCursor
		} catch (e) {
			loadMoreError =
				e instanceof Error ? e.message : 'Failed to load more messages'
		} finally {
			isLoadingMore = false
		}
	}

	/** Submits one new prompt and keeps its minted item pending until
	 * the gateway answers, so a queue snapshot published before the
	 * queue_result cannot enable controls the socket still rejects. */
	async function sendPrompt(
		content: string,
		selection: ModelSelection
	): Promise<QueueOperation> {
		const itemId = crypto.randomUUID()
		markPending(itemId)
		try {
			return await socket.sendPrompt(content, selection, itemId)
		} finally {
			clearPending(itemId)
		}
	}

	/** Moves one queued item to the front; the item id alone rides the
	 * frame. Its row's controls stay disabled until the request settles. */
	async function sendNow(itemId: string) {
		if (pendingItemIds.includes(itemId)) return
		markPending(itemId)
		try {
			await socket.sendNow(itemId)
		} catch {
			// Unconfirmed, not rejected: the next queue snapshot is the
			// truth; nothing to resubmit.
		} finally {
			clearPending(itemId)
		}
	}

	/** Pauses one queue entry for editing and returns its authoritative
	 * paused snapshot item so the composer can load its content and model;
	 * null when rejected, superseded, or not paused. */
	async function beginEdit(itemId: string): Promise<QueueItem | null> {
		if (pendingItemIds.includes(itemId)) return null
		markPending(itemId)
		try {
			const op = await socket.editBegin(itemId)
			if (op.unconfirmed || !op.accepted) {
				return null
			}
			const item = queueItems.find((it) => it.id === itemId)
			if (item?.status !== 'paused') {
				return null
			}
			editingItemId = item.id
			return item
		} catch {
			return null
		} finally {
			clearPending(itemId)
			reconcileEditing()
		}
	}

	/** Replaces the editing entry in place. Editing clears on accepted or
	 * unconfirmed updates; a rejection keeps the composer in edit mode. */
	async function submitEdit(
		content: string,
		selection: ModelSelection
	): Promise<QueueOperation> {
		const itemId = editingItemId
		if (!itemId) {
			return { accepted: false, error: 'not editing' }
		}
		if (pendingItemIds.includes(itemId)) {
			return {
				accepted: false,
				error: 'a mutation for this item is already in flight'
			}
		}
		markPending(itemId)
		try {
			const op = await socket.editUpdate(itemId, content, selection)
			if (editingItemId === itemId && (op.accepted || op.unconfirmed)) {
				// Submit completion is not an external loss: the draft
				// stays for TextArea to clear only if unchanged.
				editingItemId = null
			}
			return op
		} finally {
			clearPending(itemId)
			reconcileEditing()
		}
	}

	return {
		get threadItems(): ThreadItem[] {
			// The flat projection the shell renders: each segment's rows
			// in segment order, boundary dividers included.
			return segments.flatMap((segment) => segment.items)
		},
		get liveItems(): ThreadItem[] {
			return liveRuns.messages
		},
		get threadError() {
			return threadError
		},
		get historyCursor() {
			return historyCursor
		},
		get isLoadingMore() {
			return isLoadingMore
		},
		get loadMoreError() {
			return loadMoreError
		},
		get socketState() {
			return socketState
		},
		get laneStatus() {
			return laneStatus
		},
		get queueItems() {
			return queueItems
		},
		get queueHeld() {
			return queueHeld
		},
		get pendingItemIds() {
			return pendingItemIds
		},
		get editingItemId() {
			return editingItemId
		},
		get editLostVersion() {
			return editLostVersion
		},
		get runningSubagents() {
			return runningSubagents
		},
		get stopDrawerOpen() {
			return stopDrawerOpen
		},
		queueLen,
		loadMore,
		sendPrompt,
		sendNow,
		beginEdit,
		submitEdit,
		interrupt() {
			socket.sendInterrupt()
			// Stop ends only the parent's run: while children keep running
			// the drawer offers to stop them too, then slides back.
			if (runningSubagents.length > 0) {
				stopDrawerOpen = true
				armStopDrawerTimer()
			}
		},
		stopSubagent(executionId: string) {
			socket.sendStopSubagent(executionId)
		},
		stopAllSubagents() {
			for (const run of runningSubagents) {
				socket.sendStopSubagent(run.executionId)
			}
			closeStopDrawer()
		},
		/** Terminal: closes the lane's socket. The projection needs no
		 * reset — the owning surface drops the whole store. */
		dispose() {
			closeStopDrawer()
			socket.close()
		}
	}
}
