import { getMemory } from '#lib/services/memory'
import type { MemoryConfig } from '#lib/types/memory'
import { errorMessage } from '#lib/utils/errors'
import type { PageLoad } from './$types'

// The page owns its single fetch: saved config and the runtime-path
// prefill. Failures stay one rendered error pair — a missing backend
// must not crash the route.
export const load: PageLoad = async ({ depends }) => {
	depends('memory:config')
	try {
		const snapshot = await getMemory()
		return {
			config: snapshot.config as MemoryConfig | null,
			defaultRuntimePath: snapshot.defaultRuntimePath,
			localSupported: snapshot.localSupported,
			error: null as string | null
		}
	} catch (e) {
		return {
			config: null as MemoryConfig | null,
			defaultRuntimePath: '',
			// The form is not rendered on a load failure; no capability
			// restriction applies.
			localSupported: true,
			error: errorMessage(e, 'Failed to load memory configuration')
		}
	}
}

export const prerender = false
