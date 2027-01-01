import { beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('#lib/services/memory', () => ({
	getMemory: vi.fn()
}))

import { getMemory } from '#lib/services/memory'
import type { GetMemoryResponse } from '#lib/types/memory'
import { load } from '../../../../../src/routes/(app)/plugins/memory/+page'

const mockGetMemory = vi.mocked(getMemory)

const snapshot: GetMemoryResponse = {
	config: {
		mode: 'local',
		external: { apiKeySet: false },
		local: {
			runtimePath: '/var/lib/ava/hindsight',
			installIfMissing: true,
			avaProvisioned: true
		}
	},
	defaultRuntimePath: '/var/lib/ava/hindsight',
	localSupported: true
}

function loadEvent(): Parameters<typeof load>[0] {
	return {
		depends: vi.fn()
	} as unknown as Parameters<typeof load>[0]
}

describe('memory page load', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	it('returns the snapshot and registers the dependency', async () => {
		mockGetMemory.mockResolvedValue(snapshot)
		const event = loadEvent()

		const result = (await load(event)) as {
			config: unknown
			defaultRuntimePath: string
			localSupported: boolean
			error: string | null
		}

		expect(event.depends).toHaveBeenCalledWith('memory:config')
		expect(mockGetMemory).toHaveBeenCalled()
		expect(result.config).toEqual(snapshot.config)
		expect(result.defaultRuntimePath).toBe('/var/lib/ava/hindsight')
		expect(result.localSupported).toBe(true)
		expect(result.error).toBeNull()
	})

	it('renders a failed fetch as an error pair, not a crash', async () => {
		mockGetMemory.mockRejectedValue(new Error('backend down'))

		const result = (await load(loadEvent())) as {
			config: unknown
			error: string | null
		}

		expect(result.config).toBeNull()
		expect(result.error).toBe('backend down')
	})
})
