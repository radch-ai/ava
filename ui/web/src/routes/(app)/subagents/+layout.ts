import { getSubagents } from '#lib/services/subagent'
import type { SubagentIdentity } from '#lib/types/agent'
import { errorMessage } from '#lib/utils/errors'
import type { LayoutLoad } from './$types'

// The layout owns the single fetch of the subagent list: the sidebar
// renders it, and the detail pages reuse the identity through
// `parent()`. A failure stays a rendered error pair instead of
// failing the whole layout.
export const load: LayoutLoad = async ({ depends }) => {
	depends('subagents:sidebar')
	const subagents = await getSubagents()
		.then((rows): { rows: SubagentIdentity[]; error: string | null } => ({
			rows,
			error: null
		}))
		.catch((e): { rows: SubagentIdentity[]; error: string | null } => ({
			rows: [],
			error: errorMessage(e, 'Failed to load subagents')
		}))
	return {
		subagents: subagents.rows,
		subagentsError: subagents.error
	}
}

export const prerender = false
