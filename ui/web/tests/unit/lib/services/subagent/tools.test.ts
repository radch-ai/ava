import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { GetAgentToolsResponse } from '#lib/types/tool'

vi.mock('#lib/services/api', () => ({
	api: {
		get: vi.fn(),
		patch: vi.fn()
	}
}))

import { type ApiResponsePromise, api } from '#lib/services/api'
import {
	getSubagentTools,
	toggleSubagentMcp,
	toggleSubagentTool
} from '#lib/services/subagent'

const NOTES_SERVER_ID = '71db25de-e64b-49c1-b580-22b160ae00af'

const listing: GetAgentToolsResponse = {
	tools: [
		{
			id: 'duckduckgo_search',
			name: 'DuckDuckGo Search',
			description: 'Searches the web and returns the top results.',
			globalEnabled: true,
			locallyDisabled: false,
			kind: 'builtin'
		},
		{
			id: `${NOTES_SERVER_ID}:fetch_note`,
			name: 'fetch_note',
			description: 'Reads one note.',
			globalEnabled: true,
			locallyDisabled: true,
			kind: 'mcp',
			serverId: NOTES_SERVER_ID
		}
	],
	servers: [
		{
			serverId: NOTES_SERVER_ID,
			name: 'Notes MCP',
			agentEnabled: false,
			serverEnabled: true,
			catalogState: 'active'
		}
	]
}

function mockJson<T>(value: T): void {
	vi.mocked(api.get).mockReturnValue({
		json: async () => value
	} as ApiResponsePromise)
	vi.mocked(api.patch).mockReturnValue({
		json: async () => value
	} as ApiResponsePromise)
}

describe('subagent/tools service', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	it('lists the tools and MCP gates for one subagent', async () => {
		mockJson(listing)

		await expect(getSubagentTools('librarian')).resolves.toEqual(listing)

		expect(api.get).toHaveBeenCalledWith('subagent/librarian/tools')
	})

	it('sends an explicit tool preference and returns the refreshed listing', async () => {
		mockJson(listing)

		await expect(
			toggleSubagentTool('librarian', 'duckduckgo_search', {
				enabled: false
			})
		).resolves.toEqual(listing)
		await expect(
			toggleSubagentTool('librarian', 'duckduckgo_search', {
				enabled: true
			})
		).resolves.toEqual(listing)

		expect(api.patch).toHaveBeenNthCalledWith(
			1,
			'subagent/librarian/tools/duckduckgo_search',
			{ json: { enabled: false } }
		)
		expect(api.patch).toHaveBeenNthCalledWith(
			2,
			'subagent/librarian/tools/duckduckgo_search',
			{ json: { enabled: true } }
		)
	})

	it('sends an MCP gate preference and returns the refreshed listing', async () => {
		mockJson(listing)

		await expect(
			toggleSubagentMcp('librarian', NOTES_SERVER_ID, { enabled: false })
		).resolves.toEqual(listing)
		await expect(
			toggleSubagentMcp('librarian', NOTES_SERVER_ID, { enabled: true })
		).resolves.toEqual(listing)

		expect(api.patch).toHaveBeenNthCalledWith(
			1,
			`subagent/librarian/mcp/${NOTES_SERVER_ID}`,
			{ json: { enabled: false } }
		)
		expect(api.patch).toHaveBeenNthCalledWith(
			2,
			`subagent/librarian/mcp/${NOTES_SERVER_ID}`,
			{ json: { enabled: true } }
		)
	})

	it('propagates read and write failures', async () => {
		vi.mocked(api.get).mockReturnValue({
			json: async () => Promise.reject(new Error('tools unavailable'))
		} as ApiResponsePromise)
		vi.mocked(api.patch).mockReturnValue({
			json: async () => Promise.reject(new Error('preference rejected'))
		} as ApiResponsePromise)

		await expect(getSubagentTools('ghost')).rejects.toThrow('tools unavailable')
		await expect(
			toggleSubagentTool('librarian', 'duckduckgo_search', { enabled: false })
		).rejects.toThrow('preference rejected')
		await expect(
			toggleSubagentMcp('librarian', NOTES_SERVER_ID, { enabled: true })
		).rejects.toThrow('preference rejected')
	})
})
