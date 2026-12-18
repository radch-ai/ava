/**
 * Live run state: the conversation tail assembled from gateway frames
 * while runs are in progress. Ephemeral by design — nothing here persists;
 * a snapshot or a settled run hands the rows to the stored thread.
 *
 * Rows carry server identities: the user row a prompt's start committed
 * (user_message_id), the queue item id that streams the answer, and the
 * invocation id for a fallback line while no committed call item exists.
 * Committed tool items are keyed by the assistant row id plus the provider
 * call id in conversation state; a reconnecting device's prefix invocations
 * patch those stored items in place instead of losing pending calls.
 */

import type { ThreadItem } from '#lib/types/agent'
import type { AgentSocketEvent } from './ws'

/** The live tail's rows are display rows: one shape with the stored
 * thread's. */
type LiveMessage = ThreadItem

/** The runtime state a synchronization hand-off restores: the run in
 * flight and its streamed answer so far. Committed tool items live in the
 * stored page; the prefix's invocations patch them in conversation state. */
interface LiveSnapshot {
	itemId: string
	/** The started run's persisted user row, when the item is a prompt. */
	userRow?: { id: string; content: string }
	text: string
}

/** Creates the live-tail store for one conversation surface. */
export function createLiveRuns() {
	let messages = $state<LiveMessage[]>([])

	/** Adds one fallback invocation row while it runs, used when no
	 * committed call item exists yet; the server's invocation id is the
	 * row key. */
	function beginTool(inv: {
		invocationId: string
		runId: string
		callId: string
		name: string
		args: string
	}) {
		if (messages.some((m) => m.id === inv.invocationId)) {
			return
		}
		messages.push({
			id: inv.invocationId,
			role: 'tool',
			runId: inv.runId,
			content: '',
			pending: true,
			tool: {
				callId: inv.callId,
				name: inv.name,
				args: inv.args,
				result: ''
			}
		})
	}

	/** Completes one fallback invocation's row, keyed by its server
	 * identity. */
	function finishTool(
		invocationId: string,
		result: string,
		error?: string | null
	) {
		const existing = messages.find((m) => m.id === invocationId)
		if (!existing?.tool) {
			return
		}
		existing.tool.result = result
		existing.tool.error = error ?? undefined
		existing.pending = false
	}

	/** Retires one invocation's live row: its outcome committed, so the
	 * stored display carries it and the tail must not repeat it. */
	function retireTool(invocationId: string) {
		messages = messages.filter((m) => m.id !== invocationId)
	}

	/** Folds one transient gateway frame into the tail; durable facts
	 * arrive through the surface's lifecycle reducer instead. */
	function applyEvent(event: AgentSocketEvent) {
		switch (event.type) {
			case 'message_chunk': {
				// The gateway never streams an empty delta: one would
				// mint an empty assistant row, which the reasoning
				// marker's structural predicate would then remove as
				// its own stand-in.
				if (event.data.delta === '') return
				const existing = messages.find((m) => m.id === event.data.id)
				if (existing) {
					existing.content += event.data.delta
				} else {
					messages.push({
						id: event.data.id,
						role: 'assistant',
						content: event.data.delta
					})
				}
				break
			}
			case 'error':
				// A tool-attributed failure adds no bubble — the tool's own
				// row shows it. The failed run's streamed text stands: the
				// terminal event replaces it with the row the backend
				// committed, so there is nothing to unpin here.
				if (!event.data.tool) {
					const runId = event.data.run_id ?? ''
					if (runId) clearErrors(runId)
					messages.push({
						id: `local-${crypto.randomUUID()}`,
						role: 'error',
						content: event.data.message,
						...(runId ? { runId } : {})
					})
				}
				break
			case 'lane_status': {
				// While the lane reports the model reasoning, a marker
				// stands in for the answer row that does not exist yet;
				// the lane always lowers the signal before the run
				// ends, which removes it. Any empty assistant row is
				// the marker: the gateway never streams an empty
				// delta, and a restored prefix's empty answer row is
				// the stand-in rather than a duplicate.
				if (event.data.reasoning) {
					const standsIn = messages.some(
						(m) => m.role === 'assistant' && !m.content
					)
					if (!standsIn) {
						messages.push({
							id: `local-${crypto.randomUUID()}`,
							role: 'assistant',
							content: ''
						})
					}
				} else {
					messages = messages.filter(
						(m) => !(m.role === 'assistant' && !m.content)
					)
				}
				// The compacting signal carries the same in-stream
				// indicator the thinking pulse renders: while the lane
				// summarizes — the claim's prep or a mid-loop
				// rotation — the marker row stands in, and the lane
				// lowering the signal removes it.
				if (event.data.compacting) {
					if (!messages.some((m) => m.role === 'compacting')) {
						messages.push({
							id: 'local-compacting',
							role: 'compacting',
							content: ''
						})
					}
				} else {
					messages = messages.filter((m) => m.role !== 'compacting')
				}
				break
			}
		}
	}

	/** Replaces the tail with the synchronization hand-off's runtime state:
	 * an authoritative replacement, not an append. Stale live-only rows —
	 * a previous process's prefix, spinners, markers — are gone. */
	function replaceWith(snapshot: LiveSnapshot | undefined) {
		if (!snapshot) {
			// No run is in progress: the tail holds nothing authoritative.
			messages = []
			return
		}
		const restored: LiveMessage[] = []
		if (snapshot.userRow) {
			restored.push({
				id: snapshot.userRow.id,
				role: 'user',
				content: snapshot.userRow.content
			})
		}
		if (snapshot.text) {
			restored.push({
				id: snapshot.itemId,
				role: 'assistant',
				content: snapshot.text
			})
		}
		messages = restored
	}

	/** Settles a finished run: its rows are committed now, so their live
	 * copies go — the streamed answer and its tool rows by item id, the
	 * user rows the event carried by their ids, and the error rows it
	 * committed. Rows of a run still in progress stay. */
	function settleRun(
		id: string,
		persistedUserIds: string[],
		persistedErrors: string[] = []
	) {
		const users = new Set(persistedUserIds)
		const errors = new Set(persistedErrors)
		messages = messages.filter(
			(m) =>
				m.id !== id &&
				!(m.role === 'tool' && (m.runId ?? '') === id) &&
				!(m.role === 'user' && users.has(m.id)) &&
				!(m.role === 'error' && ((m.runId ?? '') === id || errors.has(m.id)))
		)
	}

	/** Drops a run's transient error rows when it reports again or starts. */
	function clearErrors(runId: string) {
		messages = messages.filter(
			(m) => !(m.role === 'error' && m.runId === runId)
		)
	}

	/** Takes the tail's rows for freezing at a thread boundary: returns
	 * them and clears the tail, dropping transient markers (empty
	 * assistant rows, the compacting pulse, and transient error bubbles
	 * — pure UI that must not be pinned into stored display). */
	function takeRows(): LiveMessage[] {
		const taken = messages.filter(
			(m) =>
				!(m.role === 'assistant' && !m.content) &&
				m.role !== 'compacting' &&
				m.role !== 'error'
		)
		messages = []
		return taken
	}

	return {
		get messages() {
			return messages
		},
		beginTool,
		finishTool,
		retireTool,
		applyEvent,
		replaceWith,
		settleRun,
		clearErrors,
		takeRows
	}
}
