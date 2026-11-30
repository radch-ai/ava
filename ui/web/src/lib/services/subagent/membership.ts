import type {
	AgentSubagentMembership,
	AgentWithMembership,
	GetAgentSubagentsResponse,
	GetSubagentAgentsResponse,
	SetAgentSubagentEnabledRequest,
	SubagentWithMembership
} from '#lib/types/agent'
import { api } from '../api'

/**
 * Every agent and whether it uses this subagent — the Used by read.
 * The system superagent is included: this is the complete team list,
 * not the user-agent sidebar list.
 */
export async function getSubagentAgents(
	subagentId: string
): Promise<AgentWithMembership[]> {
	const response = await api
		.get(`subagent/${subagentId}/agents`)
		.json<GetSubagentAgentsResponse>()
	return response.agents
}

/**
 * Every subagent configuration and whether this agent uses it.
 * Disabled pairs stay listed; an absent pair reads as disabled.
 */
export async function getAgentSubagents(
	agentId: string
): Promise<SubagentWithMembership[]> {
	const response = await api
		.get(`agent/${agentId}/subagents`)
		.json<GetAgentSubagentsResponse>()
	return response.subagents
}

/**
 * Set one pair's desired state. The response is the confirmed pair;
 * membership is independent of both configuration saves.
 */
export async function setAgentSubagentEnabled(
	agentId: string,
	subagentId: string,
	enabled: boolean
): Promise<AgentSubagentMembership> {
	return api
		.patch(`agent/${agentId}/subagents/${subagentId}`, {
			json: { enabled } satisfies SetAgentSubagentEnabledRequest
		})
		.json<AgentSubagentMembership>()
}
