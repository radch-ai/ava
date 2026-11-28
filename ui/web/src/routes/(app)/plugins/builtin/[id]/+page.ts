import { error } from '@sveltejs/kit'

import type { PageLoad } from './$types'

// A builtin tool's page: the layout's tool list already holds the
// row; a missing id is a real 404.
export const load: PageLoad = async ({ params, parent }) => {
	const { tools, toolsError } = await parent()
	if (toolsError) error(500, toolsError)
	const tool = tools.find(
		(row) => row.id === params.id && row.kind === 'builtin'
	)
	if (!tool) error(404, 'Built-in tool not found')
	return { tool }
}

export const prerender = false
