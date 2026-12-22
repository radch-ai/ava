import { beforeEach, describe, expect, it, vi } from 'vitest'
import type {
	AgentWithMembership,
	SubagentConfigWithIdentity,
	SubagentIdentity
} from '#lib/types/agent'

vi.mock('#lib/services/subagent', () => ({
	getSubagentAgents: vi.fn(),
	getSubagentConfig: vi.fn()
}))

import * as subagentService from '#lib/services/subagent'
import { load } from '#routes/subagents/[id]/+page'

const identity: SubagentIdentity = {
	id: 'librarian',
	name: 'Librarian',
	icon: 'globe'
}

const config: SubagentConfigWithIdentity = {
	...identity,
	callingAgentDescription: 'Finds sources and returns cited findings',
	model: null,
	soul: { personality: 'Patient', identity: 'Research worker' },
	operatingInstructions: 'Cite sources',
	toolsContext: ''
}

const ava: AgentWithMembership = {
	id: '_superagent',
	name: 'Ava',
	icon: 'message-square',
	enabled: true
}

// The event shape the load consumes: the layout already resolved the
// identity, so the parent stub is the whole fixture it needs.
interface DetailLoad {
	identity: SubagentIdentity
	config: SubagentConfigWithIdentity
	memberships: AgentWithMembership[]
	membershipsError: string | null
}

function run(subagents: SubagentIdentity[] = [identity]): Promise<DetailLoad> {
	// The stub carries only the fields this load reads.
	return load({
		params: { id: 'librarian' },
		parent: async () => ({ subagents, subagentsError: null })
	} as never) as Promise<DetailLoad>
}

describe('subagent detail load', () => {
	beforeEach(() => {
		vi.resetAllMocks()
	})

	it('returns the configuration and the team together', async () => {
		vi.mocked(subagentService.getSubagentConfig).mockResolvedValue(config)
		vi.mocked(subagentService.getSubagentAgents).mockResolvedValue([ava])

		const data = await run()

		expect(data).toMatchObject({
			identity,
			config,
			memberships: [ava],
			membershipsError: null
		})
	})

	it('keeps the editor when the team read fails', async () => {
		vi.mocked(subagentService.getSubagentConfig).mockResolvedValue(config)
		vi.mocked(subagentService.getSubagentAgents).mockRejectedValue(
			new Error('Team unavailable')
		)

		const data = await run()

		expect(data.config).toEqual(config)
		expect(data.memberships).toEqual([])
		expect(data.membershipsError).toBe('Team unavailable')
	})

	it('fails with a 404 when the id is not in the layout list', async () => {
		await expect(run([])).rejects.toMatchObject({ status: 404 })
		expect(subagentService.getSubagentConfig).not.toHaveBeenCalled()
	})
})
