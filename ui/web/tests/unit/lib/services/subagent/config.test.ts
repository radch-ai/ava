import { beforeEach, describe, expect, it, vi } from 'vitest'
import type {
	SubagentConfig,
	SubagentConfigPatch,
	SubagentConfigWithIdentity,
	SubagentIdentity
} from '#lib/types/agent'

vi.mock('#lib/services/api', () => ({
	api: {
		get: vi.fn(),
		patch: vi.fn(),
		post: vi.fn(),
		delete: vi.fn()
	}
}))

import { type ApiResponsePromise, api } from '#lib/services/api'
import {
	createSubagent,
	deleteSubagent,
	getSubagentConfig,
	getSubagents,
	updateSubagentConfig
} from '#lib/services/subagent'

const librarian: SubagentConfig & Pick<SubagentIdentity, 'name' | 'icon'> = {
	name: 'Librarian',
	icon: 'globe',
	callingAgentDescription: 'Finds sources and returns cited findings.',
	model: null,
	soul: { personality: 'Patient', identity: 'Research worker' },
	operatingInstructions: 'Cite sources',
	toolsContext: ''
}

/** The detail body the API answers: identity plus every editable field
 * at one level. */
const toDetail = (
	config: SubagentConfig & Pick<SubagentIdentity, 'name' | 'icon'>,
	id = 'librarian'
): SubagentConfigWithIdentity => ({ id, ...config })

describe('subagent/config service', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	describe('getSubagents', () => {
		it('lists subagent identities', async () => {
			const rows = [{ id: 'librarian', name: 'Librarian', icon: 'globe' }]
			vi.mocked(api.get).mockReturnValue({
				json: async () => ({ subagents: rows })
			} as ApiResponsePromise)

			const result = await getSubagents()

			expect(api.get).toHaveBeenCalledWith('subagents')
			expect(result).toEqual(rows)
		})
	})

	describe('getSubagentConfig', () => {
		it('fetches one subagent configuration', async () => {
			const detail = toDetail(librarian)
			vi.mocked(api.get).mockReturnValue({
				json: async () => detail
			} as ApiResponsePromise)

			const result = await getSubagentConfig('librarian')

			expect(api.get).toHaveBeenCalledWith('subagent/librarian/config')
			expect(result).toEqual(detail)
		})

		it('propagates errors from api', async () => {
			const error = new Error('Not found')
			vi.mocked(api.get).mockReturnValue({
				json: async () => Promise.reject(error)
			} as ApiResponsePromise)

			await expect(getSubagentConfig('ghost')).rejects.toThrow('Not found')
		})
	})

	describe('updateSubagentConfig', () => {
		it('patches only the fields it carries', async () => {
			const patch: SubagentConfigPatch = {
				operatingInstructions: 'Shush'
			}
			const detail = toDetail({ ...librarian, operatingInstructions: 'Shush' })
			vi.mocked(api.patch).mockReturnValue({
				json: async () => detail
			} as ApiResponsePromise)

			const result = await updateSubagentConfig('librarian', patch)

			expect(api.patch).toHaveBeenCalledWith('subagent/librarian/config', {
				json: patch
			})
			expect(result).toEqual(detail)
		})
	})

	describe('createSubagent', () => {
		it('posts the configuration and returns the server-minted id', async () => {
			vi.mocked(api.post).mockReturnValue({
				json: async () => ({ id: 'librarian' })
			} as ApiResponsePromise)

			const result = await createSubagent(librarian)

			expect(api.post).toHaveBeenCalledWith('subagent', { json: librarian })
			expect(result).toEqual({ id: 'librarian' })
		})
	})

	describe('deleteSubagent', () => {
		it('deletes by id', async () => {
			vi.mocked(api.delete).mockReturnValue({} as ApiResponsePromise)

			await deleteSubagent('librarian')

			expect(api.delete).toHaveBeenCalledWith('subagent/librarian')
		})
	})
})
