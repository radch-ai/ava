import { getMcpServers } from '#lib/services/mcp'
import { getTools } from '#lib/services/tools'
import type { McpServer } from '#lib/types/mcp'
import type { Tool } from '#lib/types/tool'
import { errorMessage } from '#lib/utils/errors'
import type { LayoutLoad } from './$types'

// The layout owns the single fetch of servers and tools: the sidebar
// derives its installed list from them and the detail pages reuse
// them through `parent()`, so nothing is fetched twice. Failures stay
// rendered error pairs instead of failing the whole layout.
export const load: LayoutLoad = async ({ depends }) => {
	depends('plugins:sidebar')
	// Both fetches run concurrently; each settles into its error pair,
	// so neither waits on the other's failure.
	const [servers, tools] = await Promise.all([
		getMcpServers()
			.then((rows): { rows: McpServer[]; error: string | null } => ({
				rows,
				error: null
			}))
			.catch((e): { rows: McpServer[]; error: string | null } => ({
				rows: [],
				error: errorMessage(e, 'Failed to load MCP servers')
			})),
		getTools()
			.then((rows): { rows: Tool[]; error: string | null } => ({
				rows,
				error: null
			}))
			.catch((e): { rows: Tool[]; error: string | null } => ({
				rows: [],
				error: errorMessage(e, 'Failed to load tools')
			}))
	])
	return {
		servers: servers.rows,
		serversError: servers.error,
		tools: tools.rows,
		toolsError: tools.error
	}
}

export const prerender = false
