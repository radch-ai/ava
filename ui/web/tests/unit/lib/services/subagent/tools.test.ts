import { type SetupServer, setupServer } from 'msw/node'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import {
	createSeedData,
	type MockStore,
	NOTES_SERVER_ID
} from '#lib/mocks/data'
import { createHandlers } from '#lib/mocks/handlers'
import { createAgent, getAgentTools } from '#lib/services/agent/config'
import { deleteMcpServer } from '#lib/services/mcp'
import {
	createSubagent,
	deleteSubagent,
	getSubagentTools,
	toggleSubagentMcp,
	toggleSubagentTool
} from '#lib/services/subagent'
import { createDefaultHeartbeatConfig } from '#lib/types/agent'
import type { ToggleAgentToolRequest } from '#lib/types/tool'

// The subagent tool services over a fresh mock store per test: the
// persisted owner-local state is the observable, never a request-shape
// echo. The seeded subagent `librarian` and the agent created as
// `Librarian` share a display name on purpose: the server mints their
// ids, and their preferences must still stay apart.
let server: SetupServer
let store: MockStore

beforeEach(() => {
	store = createSeedData()
	server = setupServer(...createHandlers(store))
	server.listen()
})

afterEach(() => {
	server.close()
})

describe('subagent/tools service', () => {
	it('inherits the catalog by default and persists a toggle', async () => {
		const initial = await getSubagentTools('librarian')
		expect(
			initial.tools.find((tool) => tool.id === 'duckduckgo_search')
				?.locallyDisabled
		).toBe(false)

		await toggleSubagentTool('librarian', 'duckduckgo_search', {
			enabled: false
		})
		const after = await getSubagentTools('librarian')
		expect(
			after.tools.find((tool) => tool.id === 'duckduckgo_search')
				?.locallyDisabled
		).toBe(true)

		await toggleSubagentTool('librarian', 'duckduckgo_search', {
			enabled: true
		})
		const restored = await getSubagentTools('librarian')
		expect(
			restored.tools.find((tool) => tool.id === 'duckduckgo_search')
				?.locallyDisabled
		).toBe(false)
	})

	it('flips the MCP gate without touching per-tool choices', async () => {
		await toggleSubagentTool('librarian', `${NOTES_SERVER_ID}:fetch_note`, {
			enabled: false
		})

		const on = await toggleSubagentMcp('librarian', NOTES_SERVER_ID, {
			enabled: true
		})
		expect(
			on.servers.find((server) => server.serverId === NOTES_SERVER_ID)
				?.agentEnabled
		).toBe(true)
		expect(
			on.tools.find((tool) => tool.id === `${NOTES_SERVER_ID}:fetch_note`)
				?.locallyDisabled
		).toBe(true)

		const off = await toggleSubagentMcp('librarian', NOTES_SERVER_ID, {
			enabled: false
		})
		expect(
			off.servers.find((server) => server.serverId === NOTES_SERVER_ID)
				?.agentEnabled
		).toBe(false)
		expect(
			off.tools.find((tool) => tool.id === `${NOTES_SERVER_ID}:fetch_note`)
				?.locallyDisabled
		).toBe(true)
	})

	it('keeps agent and subagent preferences separate under one name', async () => {
		const agent = await createAgent({
			name: 'Librarian',
			icon: 'globe',
			soul: { personality: '', identity: '' },
			operatingInstructions: '',
			toolsContext: '',
			heartbeat: createDefaultHeartbeatConfig()
		})

		await toggleSubagentTool('librarian', 'duckduckgo_search', {
			enabled: false
		})

		const subagent = await getSubagentTools('librarian')
		expect(
			subagent.tools.find((tool) => tool.id === 'duckduckgo_search')
				?.locallyDisabled
		).toBe(true)

		// The agent behind the same name still inherits the tool.
		const agentTools = await getAgentTools(agent.id)
		expect(
			agentTools.tools.find((tool) => tool.id === 'duckduckgo_search')
				?.locallyDisabled
		).toBe(false)
	})

	it('rejects an unknown subagent', async () => {
		await expect(getSubagentTools('ghost')).rejects.toThrow(
			'Subagent "ghost" not found'
		)
	})

	it('rejects an unknown tool, an unknown server and a missing switch', async () => {
		await expect(
			toggleSubagentTool('librarian', 'nope', { enabled: false })
		).rejects.toThrow('Tool "nope" not found')
		await expect(
			toggleSubagentMcp('librarian', 'ghost', { enabled: true })
		).rejects.toThrow('MCP server "ghost" not found')
		await expect(
			toggleSubagentTool(
				'librarian',
				'duckduckgo_search',
				{} as ToggleAgentToolRequest
			)
		).rejects.toThrow('enabled is required')
	})

	it('drops the subagent opt-out with the server that owned the tool', async () => {
		await toggleSubagentTool('librarian', `${NOTES_SERVER_ID}:fetch_note`, {
			enabled: false
		})
		expect(
			store.subagentDisabledTools
				.get('librarian')
				?.has(`${NOTES_SERVER_ID}:fetch_note`)
		).toBe(true)

		await deleteMcpServer(NOTES_SERVER_ID)

		expect(
			store.subagentDisabledTools
				.get('librarian')
				?.has(`${NOTES_SERVER_ID}:fetch_note`)
		).toBe(false)
		expect(
			(await getSubagentTools('librarian')).tools.some(
				(tool) => tool.id === `${NOTES_SERVER_ID}:fetch_note`
			)
		).toBe(false)
	})

	it('starts a recreated subagent with fresh preferences', async () => {
		await toggleSubagentTool('librarian', 'duckduckgo_search', {
			enabled: false
		})
		await deleteSubagent('librarian')

		const recreated = await createSubagent({
			name: 'Librarian',
			icon: 'globe',
			callingAgentDescription: 'Finds sources',
			soul: { personality: '', identity: '' },
			operatingInstructions: '',
			toolsContext: '',
			model: null
		})

		const tools = await getSubagentTools(recreated.id)
		expect(
			tools.tools.find((tool) => tool.id === 'duckduckgo_search')
				?.locallyDisabled
		).toBe(false)
	})
})
