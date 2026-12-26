import { beforeEach, describe, expect, it, vi } from 'vitest'
import type {
	AgentSubagentMembership,
	AgentWithMembership,
	SubagentWithMembership
} from '#lib/types/agent'

vi.mock('#lib/services/api', () => ({
	api: {
		get: vi.fn(),
		patch: vi.fn()
	}
}))

import { type ApiResponsePromise, api } from '#lib/services/api'
import {
	getAgentSubagents,
	getSubagentAgents,
	setAgentSubagentEnabled
} from '#lib/services/subagent'

const agents: AgentWithMembership[] = [
	{ id: '_superagent', name: 'Ava', icon: 'sparkles', enabled: false },
	{ id: 'research', name: 'Research', icon: 'globe', enabled: true }
]

const subagents: SubagentWithMembership[] = [
	{ id: 'librarian', name: 'Librarian', icon: 'brain', enabled: true }
]

const confirmed: AgentSubagentMembership = {
	agentId: 'research',
	subagentId: 'librarian',
	enabled: true
}

describe('subagent/membership service', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	it('lists every agent using a subagent', async () => {
		vi.mocked(api.get).mockReturnValue({
			json: async () => ({ agents })
		} as ApiResponsePromise)

		await expect(getSubagentAgents('librarian')).resolves.toEqual(agents)

		expect(api.get).toHaveBeenCalledWith('subagent/librarian/agents')
	})

	it('lists every subagent for an agent', async () => {
		vi.mocked(api.get).mockReturnValue({
			json: async () => ({ subagents })
		} as ApiResponsePromise)

		await expect(getAgentSubagents('research')).resolves.toEqual(subagents)

		expect(api.get).toHaveBeenCalledWith('agent/research/subagents')
	})

	it('patches an enabled pair and returns the confirmed pair', async () => {
		vi.mocked(api.patch).mockReturnValue({
			json: async () => confirmed
		} as ApiResponsePromise)

		await expect(
			setAgentSubagentEnabled('research', 'librarian', true)
		).resolves.toEqual(confirmed)

		expect(api.patch).toHaveBeenCalledWith(
			'agent/research/subagents/librarian',
			{ json: { enabled: true } }
		)
	})

	it('still patches an explicit disable', async () => {
		const disabled: AgentSubagentMembership = { ...confirmed, enabled: false }
		vi.mocked(api.patch).mockReturnValue({
			json: async () => disabled
		} as ApiResponsePromise)

		await expect(
			setAgentSubagentEnabled('research', 'librarian', false)
		).resolves.toEqual(disabled)

		expect(api.patch).toHaveBeenCalledWith(
			'agent/research/subagents/librarian',
			{ json: { enabled: false } }
		)
	})

	it('propagates read failures', async () => {
		const error = new Error('membership unavailable')
		vi.mocked(api.get).mockReturnValue({
			json: async () => Promise.reject(error)
		} as ApiResponsePromise)

		await expect(getSubagentAgents('ghost')).rejects.toThrow(
			'membership unavailable'
		)
		await expect(getAgentSubagents('ghost')).rejects.toThrow(
			'membership unavailable'
		)
	})

	it('propagates patch failures', async () => {
		vi.mocked(api.patch).mockReturnValue({
			json: async () => Promise.reject(new Error('membership write failed'))
		} as ApiResponsePromise)

		await expect(
			setAgentSubagentEnabled('research', 'ghost', true)
		).rejects.toThrow('membership write failed')
	})
})
