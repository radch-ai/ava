import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as toolsService from '#lib/services/tools'
import type { Tool } from '#lib/types/tool'
import BuiltinPage from '#routes/plugins/builtin/[id]/+page.svelte'
import { invalidate } from '$app/navigation'

// The builtin page is one tool row and its gate; the service layer is
// a spy.
vi.mock('#lib/services/tools', () => ({
	toggleTool: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	invalidate: vi.fn(),
	goto: vi.fn()
}))

const builtin: Tool = {
	id: 'duckduckgo_search',
	name: 'DuckDuckGo Search',
	description: 'Search the web.',
	enabled: true,
	definitionChanged: false,
	kind: 'builtin'
}

afterEach(() => {
	cleanup()
	vi.clearAllMocks()
})

function renderPage(): void {
	render(BuiltinPage, {
		data: {
			agents: [],
			agentsError: null,
			servers: [],
			serversError: null,
			tools: [builtin],
			toolsError: null,
			tool: builtin
		}
	})
}

describe('builtin tool page', () => {
	it('renders the tool name, description, and gate switch', async () => {
		renderPage()

		await expect
			.element(page.getByRole('heading', { name: 'DuckDuckGo Search' }))
			.toBeVisible()
		await expect
			.element(
				page.getByRole('switch', {
					name: 'Enable DuckDuckGo Search globally'
				})
			)
			.toBeVisible()
	})

	it('gates through the tool toggle and refreshes the sidebar', async () => {
		vi.mocked(toolsService.toggleTool).mockResolvedValueOnce({
			...builtin,
			enabled: false
		})

		renderPage()
		await page
			.getByRole('switch', { name: 'Enable DuckDuckGo Search globally' })
			.click()
		await vi.waitFor(() =>
			expect(toolsService.toggleTool).toHaveBeenCalledWith(
				'duckduckgo_search',
				{ enabled: false }
			)
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})
})
