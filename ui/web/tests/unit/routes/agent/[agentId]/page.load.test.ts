import { HTTPError } from 'ky'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { SUPERAGENT_AGENT_ID } from '#lib/config'
import type { AgentConfigWithIdentity } from '#lib/types/agent'

vi.mock('#lib/services/agent', () => ({
	getAgentConfig: vi.fn(),
	getAgentThread: vi.fn()
}))

import { getAgentConfig, getAgentThread } from '#lib/services/agent'
import { load } from '../../../../../src/routes/(app)/agent/[agentId]/+page'

const mockGetAgentConfig = vi.mocked(getAgentConfig)
const mockGetAgentThread = vi.mocked(getAgentThread)

function configFor(id: string, name: string): AgentConfigWithIdentity {
	return {
		id,
		name,
		icon: 'bot',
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

function notFound(): HTTPError {
	return new HTTPError(
		new Response(null, { status: 404 }),
		new Request('http://localhost/api/agent/ghost/config'),
		{} as never
	)
}

function loadEvent(params: { agentId: string }): Parameters<typeof load>[0] {
	return {
		params,
		depends: vi.fn()
	} as unknown as Parameters<typeof load>[0]
}

describe('agent page load', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		mockGetAgentConfig.mockImplementation(async (id) =>
			configFor(id, id === SUPERAGENT_AGENT_ID ? 'Ava' : 'Support')
		)
		mockGetAgentThread.mockResolvedValue({
			items: [],
			nextCursor: null,
			threadId: 'thread-1'
		})
	})

	it('loads persisted detail and the thread for a user-created id', async () => {
		const result = (await load(loadEvent({ agentId: 'support' }))) as {
			agent: { id: string; name: string }
			configuration: AgentConfigWithIdentity
			thread: unknown
		}

		expect(result.agent).toEqual({
			id: 'support',
			name: 'Support',
			icon: 'bot'
		})
		expect(result.configuration.id).toBe('support')
		expect(result.thread).toEqual({
			items: [],
			nextCursor: null,
			threadId: 'thread-1'
		})
		expect(mockGetAgentConfig).toHaveBeenCalledWith('support')
		expect(mockGetAgentThread).toHaveBeenCalledWith('support')
	})

	it('loads the seeded id through the same detail lookup', async () => {
		const result = (await load(
			loadEvent({ agentId: SUPERAGENT_AGENT_ID })
		)) as {
			agent: { id: string; name: string }
			configuration: AgentConfigWithIdentity
		}

		expect(result.agent.id).toBe(SUPERAGENT_AGENT_ID)
		expect(result.agent.name).toBe('Ava')
		expect(mockGetAgentConfig).toHaveBeenCalledWith(SUPERAGENT_AGENT_ID)
		expect(mockGetAgentThread).toHaveBeenCalledWith(SUPERAGENT_AGENT_ID)
	})

	it('does not fall back to a client constant for a missing detail', async () => {
		mockGetAgentConfig.mockRejectedValueOnce(notFound())

		await expect(
			load(loadEvent({ agentId: SUPERAGENT_AGENT_ID }))
		).rejects.toMatchObject({ status: 404 })
		expect(mockGetAgentThread).not.toHaveBeenCalled()
	})

	it('rethrows non-404 detail failures instead of rendering success', async () => {
		mockGetAgentConfig.mockRejectedValueOnce(new Error('Backend unavailable'))

		await expect(load(loadEvent({ agentId: 'support' }))).rejects.toThrow(
			'Backend unavailable'
		)
	})

	it('surfaces thread errors without failing navigation', async () => {
		mockGetAgentThread.mockRejectedValueOnce(new Error('Thread unavailable'))

		const result = (await load(loadEvent({ agentId: 'support' }))) as {
			thread: unknown
			threadError: string | null
		}

		expect(result.thread).toBeNull()
		expect(result.threadError).toBe('Thread unavailable')
	})

	it('declares the per-agent detail dependency', async () => {
		const depends = vi.fn()
		const event = {
			params: { agentId: 'support' },
			depends
		} as unknown as Parameters<typeof load>[0]
		await load(event)
		expect(depends).toHaveBeenCalledWith('app:agent:support')
	})
})
