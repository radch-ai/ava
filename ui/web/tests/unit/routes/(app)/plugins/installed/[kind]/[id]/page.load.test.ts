import { describe, expect, it, vi } from 'vitest'

// The merged route's load error contract: the builtin branch's kind
// guard must answer 404, not be repainted as a 500 by its own catch.

vi.mock('#lib/services/tools', () => ({
	getTool: vi.fn(),
	toggleTool: vi.fn()
}))

vi.mock('#lib/services/mcp', () => ({
	getMcpServer: vi.fn()
}))

import { getTool } from '#lib/services/tools'
import { load } from '#routes/plugins/installed/[kind]/[id]/+page'

const run = async (kind: string, id: string): Promise<unknown> =>
	// The load reads params and depends only; the rest of the LoadEvent
	// is unused by this contract.
	Promise.resolve(
		load({
			params: { kind, id },
			depends: vi.fn()
		} as unknown as Parameters<typeof load>[0])
	).catch((e: unknown) => e)

describe('installed page load error contract', () => {
	it('an MCP tool id under builtin answers 404, not 500', async () => {
		vi.mocked(getTool).mockResolvedValue({
			id: '3f2b9c1e-8a4d-4c7e-9f1a-2b5d8e6c0a3f:search',
			name: 'search',
			kind: 'mcp',
			description: '',
			enabled: true,
			definitionChanged: false
		})
		const thrown = await run(
			'builtin',
			'3f2b9c1e-8a4d-4c7e-9f1a-2b5d8e6c0a3f:search'
		)
		expect(thrown).toMatchObject({
			status: 404,
			body: { message: 'Built-in tool not found' }
		})
	})

	it('an unknown kind answers 404', async () => {
		const thrown = await run('widget', 'x')
		expect(thrown).toMatchObject({
			status: 404,
			body: { message: 'Unknown plugin kind' }
		})
	})

	it('a transport failure answers 500', async () => {
		vi.mocked(getTool).mockRejectedValue(new Error('boom'))
		const thrown = await run('builtin', 'x')
		expect(thrown).toMatchObject({ status: 500 })
	})
})
