import { beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('#lib/services/api', () => ({
	api: { get: vi.fn(), put: vi.fn(), post: vi.fn(), delete: vi.fn() }
}))

import { type ApiResponsePromise, api } from '#lib/services/api'
import {
	applyMemoryUpdate,
	checkMemoryUpdates,
	deleteMemoryApiKey,
	getMemory,
	saveMemory,
	testMemoryConnection
} from '#lib/services/memory'
import type { GetMemoryResponse, PutMemoryRequest } from '#lib/types/memory'

const snapshot: GetMemoryResponse = {
	config: {
		mode: 'external',
		external: { baseUrl: 'https://hindsight.example.com', apiKeySet: true },
		local: { installIfMissing: false, avaProvisioned: false }
	},
	defaultRuntimePath: '/var/lib/ava/hindsight',
	localSupported: true
}

const draft: PutMemoryRequest = {
	mode: 'local',
	external: {},
	local: { runtimePath: '/var/lib/ava/hindsight', installIfMissing: true }
}

describe('memory service', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	it('saves a draft and returns the fresh snapshot', async () => {
		vi.mocked(api.put).mockReturnValue({
			json: async () => snapshot
		} as ApiResponsePromise)

		await expect(saveMemory(draft)).resolves.toEqual(snapshot)
		expect(api.put).toHaveBeenCalledWith('memory', {
			json: draft,
			timeout: 47 * 60_000
		})
	})

	it('tests a draft without saving it', async () => {
		const result = { ok: true, message: 'Connected.' }
		vi.mocked(api.post).mockReturnValue({
			json: async () => result
		} as ApiResponsePromise)

		await expect(testMemoryConnection(draft)).resolves.toEqual(result)
		expect(api.post).toHaveBeenCalledWith('memory/test', {
			json: draft,
			timeout: 47 * 60_000
		})
	})

	it('checks updates for the saved installation', async () => {
		const result = {
			updateAvailable: true,
			currentVersion: '0.4.12',
			latestVersion: '0.4.13',
			releaseUrl:
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
		}
		vi.mocked(api.post).mockReturnValue({
			json: async () => result
		} as ApiResponsePromise)

		await expect(checkMemoryUpdates()).resolves.toEqual(result)
		expect(api.post).toHaveBeenCalledWith('memory/updates/check', {
			timeout: 60_000
		})
	})

	it('applies an update', async () => {
		const result = { result: { ok: true, message: 'Updated.' } }
		vi.mocked(api.post).mockReturnValue({
			json: async () => result
		} as ApiResponsePromise)

		await expect(applyMemoryUpdate()).resolves.toEqual(result)
		expect(api.post).toHaveBeenCalledWith('memory/updates/apply', {
			timeout: 47 * 60_000
		})
	})

	it('propagates request failures', async () => {
		vi.mocked(api.get).mockReturnValue({
			json: async () => {
				throw new Error('Failed to load memory configuration')
			}
		} as unknown as ApiResponsePromise)

		await expect(getMemory()).rejects.toThrow(
			'Failed to load memory configuration'
		)
	})

	it('deletes the stored external key without a body', async () => {
		vi.mocked(api.delete).mockReturnValue({} as ApiResponsePromise)

		await expect(deleteMemoryApiKey()).resolves.toBeUndefined()
		expect(api.delete).toHaveBeenCalledWith('memory/api-key')
	})
})
