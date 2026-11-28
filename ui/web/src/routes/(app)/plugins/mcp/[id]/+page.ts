import { error } from '@sveltejs/kit'

import type { PageLoad } from './$types'

// The layout already fetched servers and tools; this load only picks
// this server's slice out of the parent data. A missing id is a real
// 404; a failed fetch surfaces as a load error instead.
export const load: PageLoad = async ({ params, parent }) => {
	const { servers, serversError, tools, toolsError } = await parent()
	if (serversError) error(500, serversError)
	const server = servers.find((row) => row.id === params.id)
	if (!server) error(404, 'MCP server not found')
	return {
		server,
		tools: tools.filter((tool) => tool.serverId === params.id),
		toolsError
	}
}

export const prerender = false
