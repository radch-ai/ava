import type {
	CreateSubagentResponse,
	GetSubagentsResponse,
	SubagentConfig,
	SubagentConfigWithIdentity,
	SubagentEditableFields,
	SubagentIdentity
} from '#lib/types/agent'
import { api } from '../api'

/**
 * Fetch the user's subagent configurations. Subagents are
 * non-conversational worker configurations: the list carries identity
 * only, the detail endpoint carries the editable fields.
 */
export async function getSubagents(): Promise<SubagentIdentity[]> {
	const response = await api.get('subagents').json<GetSubagentsResponse>()
	return response.subagents as SubagentIdentity[]
}

export async function getSubagentConfig(
	id: string
): Promise<SubagentConfigWithIdentity> {
	return api.get(`subagent/${id}/config`).json<SubagentConfigWithIdentity>()
}

export async function updateSubagentConfig(
	id: string,
	patch: SubagentEditableFields
): Promise<SubagentConfigWithIdentity> {
	return api
		.patch(`subagent/${id}/config`, { json: patch })
		.json<SubagentConfigWithIdentity>()
}

/** Delete one subagent configuration; its team memberships cascade
 * with the row. */
export async function deleteSubagent(id: string) {
	await api.delete(`subagent/${id}`)
}

/**
 * Create a subagent configuration. The server derives the id from the
 * display name and rejects invalid or duplicate names; fields that
 * aren't columns are ignored.
 */
export async function createSubagent(
	configuration: SubagentConfig & Pick<SubagentIdentity, 'name' | 'icon'>
): Promise<CreateSubagentResponse> {
	return api
		.post('subagent', { json: configuration })
		.json<CreateSubagentResponse>()
}
