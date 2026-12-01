import { error } from '@sveltejs/kit'
import { HTTPError } from 'ky'

import { getMcpServer } from '#lib/services/mcp'
import { getTool } from '#lib/services/tools'
import type { Tool } from '#lib/types/tool'
import { errorMessage } from '#lib/utils/errors'
import type { PageLoad } from './$types'

// One page per kind, addressed by kind: the path says which table the
// id belongs to, so the load makes exactly one read and never falls
// back across the other kind. A local miss is a 404; any other failure
// is the page's retryable load error.
export const load: PageLoad = async ({ params, depends }) => {
	// The page scope mutations invalidate: a page refreshes by rerunning
	// its own load.
	depends('plugins:page')

	if (params.kind === 'mcp') {
		try {
			const { server, tools } = await getMcpServer(params.id)
			return { kind: 'mcp' as const, server, tools }
		} catch (e) {
			if (e instanceof HTTPError && e.response.status === 404) {
				error(404, 'MCP server not found')
			}
			error(500, errorMessage(e, 'Failed to load MCP server'))
		}
	}

	if (params.kind === 'builtin') {
		let tool: Tool
		try {
			tool = await getTool(params.id)
		} catch (e) {
			if (e instanceof HTTPError && e.response.status === 404) {
				error(404, 'Built-in tool not found')
			}
			error(500, errorMessage(e, 'Failed to load built-in tool'))
		}
		// An MCP tool id is not a built-in page even though the row
		// exists: the kind owns the page, not the id's shape. The guard
		// lives outside the try: error() throws, and the catch above
		// would repaint it as a 500.
		if (tool.kind !== 'builtin') error(404, 'Built-in tool not found')
		return { kind: 'builtin' as const, tool }
	}

	error(404, 'Unknown plugin kind')
}

export const prerender = false
