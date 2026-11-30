import { error } from '@sveltejs/kit'
import { HTTPError } from 'ky'
import {
	type AgentThread,
	getAgentConfig,
	getAgentThread
} from '#lib/services/agent'
import type { AgentConfigWithIdentity } from '#lib/types/agent'
import type { PageLoad } from './$types'

export const load: PageLoad = async ({ params, depends }) => {
	// The ky client bypasses the load event's fetch, so URL dependencies
	// cannot be tracked automatically — declare the detail dependency by hand.
	depends(`app:agent:${params.agentId}`)

	// Every agent id — seeded or user-created — resolves through the same
	// persisted detail lookup. The sidebar constants never stand in for a
	// detail record.
	let configuration: AgentConfigWithIdentity
	try {
		configuration = await getAgentConfig(params.agentId)
	} catch (e) {
		if (e instanceof HTTPError && e.response.status === 404) {
			error(404, `Agent '${params.agentId}' not found`)
		}
		throw e
	}

	// The conversation is the common initial surface; activity loads lazily
	// on the tab's first open. A thread failure stays recoverable.
	let thread: AgentThread | null = null
	let threadError: string | null = null
	try {
		thread = await getAgentThread(params.agentId)
	} catch (e) {
		threadError = e instanceof Error ? e.message : 'Failed to load conversation'
	}

	return {
		agent: {
			id: configuration.id,
			name: configuration.name,
			icon: configuration.icon
		},
		configuration,
		thread,
		threadError
	}
}

export const prerender = false
