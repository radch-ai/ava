import type { AgentIdentity, GetAgentsResponse } from '#lib/types/agent'
import { api } from '../api'

/**
 * Fetch the navigation list.
 *
 * The server excludes system ids (the `_` prefix) from this list. Clients
 * render the seeded entries from their own constants
 * (`SUPERAGENT_AGENT`), not from this list.
 */

export async function getAgents(): Promise<AgentIdentity[]> {
	const response = await api.get('agents').json<GetAgentsResponse>()
	return response.agents as AgentIdentity[]
}
