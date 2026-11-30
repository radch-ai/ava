import { error } from '@sveltejs/kit'

import { getSubagentAgents, getSubagentConfig } from '#lib/services/subagent'
import type { AgentWithMembership } from '#lib/types/agent'
import { errorMessage } from '#lib/utils/errors'
import type { PageLoad } from './$types'

// The layout already fetched the subagent list; this load picks this
// subagent's identity out of the parent data and fetches its actual
// configuration — prefilling the form through the route, never a sheet.
// The Used by team comes from its own endpoint and its failure stays a
// section-level error: an unreadable team must not hide the editor.
// A missing id is a real 404.
export const load: PageLoad = async ({ params, parent }) => {
	const { subagents, subagentsError } = await parent()
	if (subagentsError) error(500, subagentsError)
	const identity = subagents.find((row) => row.id === params.id)
	if (!identity) error(404, `Subagent "${params.id}" not found`)

	const [config, team] = await Promise.all([
		getSubagentConfig(params.id),
		getSubagentAgents(params.id).then(
			(rows): { rows: AgentWithMembership[]; error: string | null } => ({
				rows,
				error: null
			}),
			(e): { rows: AgentWithMembership[]; error: string | null } => ({
				rows: [],
				error: errorMessage(e, 'Failed to load the team')
			})
		)
	])

	return {
		identity,
		config,
		memberships: team.rows,
		membershipsError: team.error
	}
}

export const prerender = false
