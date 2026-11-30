import { type SetupServer, setupServer } from 'msw/node'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { createSeedData } from '#lib/mocks/data'
import { createHandlers } from '#lib/mocks/handlers'
import {
	deleteSubagent,
	getAgentSubagents,
	getSubagentAgents,
	setAgentSubagentEnabled
} from '#lib/services/subagent'

// The membership services over a fresh mock store per test: the
// persisted pair is the observable, never a request-shape echo.
let server: SetupServer

beforeEach(() => {
	server = setupServer(...createHandlers(createSeedData()))
	server.listen()
})

afterEach(() => {
	server.close()
})

describe('subagent/membership service', () => {
	it('lists every agent for a subagent, disabled by default', async () => {
		const agents = await getSubagentAgents('librarian')

		// The superagent is part of the complete team read, unlike the
		// user-agent sidebar list.
		expect(agents.map((agent) => agent.id)).toEqual([
			'_superagent',
			'research',
			'scribe',
			'sentinel'
		])
		expect(agents.every((agent) => !agent.enabled)).toBe(true)
	})

	it('persists a pair and reads it back in both directions', async () => {
		await expect(
			setAgentSubagentEnabled('research', 'librarian', true)
		).resolves.toEqual({
			agentId: 'research',
			subagentId: 'librarian',
			enabled: true
		})

		const usedBy = await getSubagentAgents('librarian')
		expect(usedBy.find((agent) => agent.id === 'research')?.enabled).toBe(true)
		expect(usedBy.find((agent) => agent.id === '_superagent')?.enabled).toBe(
			false
		)

		const team = await getAgentSubagents('research')
		expect(team.find((subagent) => subagent.id === 'librarian')?.enabled).toBe(
			true
		)

		// A second agent's relationship is untouched.
		const other = await getAgentSubagents('scribe')
		expect(other.find((subagent) => subagent.id === 'librarian')?.enabled).toBe(
			false
		)
	})

	it('keeps an explicit disable instead of dropping the pair', async () => {
		await setAgentSubagentEnabled('research', 'librarian', true)
		await setAgentSubagentEnabled('research', 'librarian', false)

		expect(
			(await getSubagentAgents('librarian')).find(
				(agent) => agent.id === 'research'
			)?.enabled
		).toBe(false)
		expect(
			(await getAgentSubagents('research')).find(
				(subagent) => subagent.id === 'librarian'
			)?.enabled
		).toBe(false)
	})

	it('surfaces missing parents and leaves state unchanged', async () => {
		await expect(getSubagentAgents('ghost')).rejects.toThrow(
			'Subagent "ghost" not found'
		)
		await expect(getAgentSubagents('ghost')).rejects.toThrow(
			'Agent "ghost" not found'
		)
		await expect(
			setAgentSubagentEnabled('research', 'ghost', true)
		).rejects.toThrow('Subagent "ghost" not found')

		const usedBy = await getSubagentAgents('librarian')
		expect(usedBy.every((agent) => !agent.enabled)).toBe(true)
	})

	it('drops a deleted subagent from the team reads', async () => {
		await setAgentSubagentEnabled('research', 'librarian', true)
		await deleteSubagent('librarian')

		const team = await getAgentSubagents('research')
		expect(team.some((subagent) => subagent.id === 'librarian')).toBe(false)
	})
})
