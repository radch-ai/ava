import type { ThreadMessage, ThreadTool } from '#lib/types/agent'
import { api } from '../api'

export type { ThreadMessage, ThreadTool }

/** The display head of a host task_update row. */
export interface TaskUpdateHead {
	kind: string
	event: string
	taskId: string
}

/** Parses an Ava task_update body; anything else is not a task row. */
export function parseTaskUpdate(content: string): TaskUpdateHead | null {
	let raw: unknown
	try {
		raw = JSON.parse(content)
	} catch {
		return null
	}
	if (typeof raw !== 'object' || raw === null) {
		return null
	}
	const record = raw as Record<string, unknown>
	if (
		record.type !== 'task_update' ||
		typeof record.kind !== 'string' ||
		typeof record.event !== 'string' ||
		typeof record.task_id !== 'string'
	) {
		return null
	}
	return { kind: record.kind, event: record.event, taskId: record.task_id }
}

/** True when a host row's content is an Ava task_update. */
export function isTaskUpdate(content: string): boolean {
	return parseTaskUpdate(content) !== null
}

/** Validates a tool item's nested shape; args is arbitrary JSON. */
export function isThreadTool(value: unknown): value is ThreadTool {
	if (typeof value !== 'object' || value === null) {
		return false
	}
	const t = value as Record<string, unknown>
	if (
		typeof t.callId !== 'string' ||
		typeof t.name !== 'string' ||
		typeof t.result !== 'string'
	) {
		return false
	}
	if ('error' in t && t.error !== undefined && typeof t.error !== 'string') {
		return false
	}
	return true
}

/**
 * One page of one thread, oldest→newest. A page is thread-scoped: the
 * cursor walks inside a thread and crosses into its predecessor when
 * the thread is exhausted, where the divider arrives.
 */
export interface AgentThread {
	items: ThreadMessage[]
	nextCursor: string | null
	threadId: string
}

/**
 * The display key of one row. Divider ids live in the thread-id
 * namespace, so a divider and a message can share a raw id —
 * namespacing both keeps them distinct rows.
 */
export function threadRowKey(message: { id: string; role: string }): string {
	return message.role === 'divider'
		? `divider:${message.id}`
		: `msg:${message.id}`
}

export async function getAgentThread(
	agentId: string,
	limit = 20,
	cursor?: string
): Promise<AgentThread> {
	const response = await api
		.get(`agent/${agentId}/thread`, {
			searchParams: { limit: String(limit), ...(cursor ? { cursor } : {}) }
		})
		.json<unknown>()
	return parseAgentThread(response)
}

/** Validates one page body — the display endpoint's or the synchronization
 * snapshot's, which carry the same shape. Unknown shapes are rejected rather
 * than partially rendered. */
export function parseAgentThread(thread: unknown): AgentThread {
	if (typeof thread !== 'object' || thread === null) {
		throw new Error('Invalid thread: expected an object')
	}
	const t = thread as Record<string, unknown>
	if (!Array.isArray(t.items)) {
		throw new Error('Invalid thread: items must be an array')
	}
	if (
		!('nextCursor' in t) ||
		(typeof t.nextCursor !== 'string' && t.nextCursor !== null)
	) {
		throw new Error('Invalid thread: nextCursor must be a string or null')
	}
	if (typeof t.threadId !== 'string') {
		throw new Error('Invalid thread: threadId must be a string')
	}
	for (const item of t.items) {
		if (typeof item !== 'object' || item === null) {
			throw new Error('Invalid message: malformed message structure')
		}
		const msg = item as Record<string, unknown>
		if (
			typeof msg.id !== 'string' ||
			typeof msg.content !== 'string' ||
			typeof msg.createdAt !== 'string' ||
			(msg.role !== 'user' &&
				msg.role !== 'assistant' &&
				msg.role !== 'tool' &&
				msg.role !== 'error' &&
				msg.role !== 'divider')
		) {
			throw new Error('Invalid message: malformed message structure')
		}
		if ('isSummary' in msg && typeof msg.isSummary !== 'boolean') {
			throw new Error('Invalid message: malformed message structure')
		}
		if ('isHost' in msg && typeof msg.isHost !== 'boolean') {
			throw new Error('Invalid message: malformed message structure')
		}
		if ('runId' in msg && typeof msg.runId !== 'string') {
			throw new Error('Invalid message: malformed message structure')
		}
		if (msg.role === 'tool' && !isThreadTool(msg.tool)) {
			throw new Error('Invalid message: malformed message structure')
		}
	}
	return {
		items: t.items as ThreadMessage[],
		nextCursor: t.nextCursor as string | null,
		threadId: t.threadId
	}
}
