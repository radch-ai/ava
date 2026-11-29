import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as mcpService from '#lib/services/mcp'
import * as toolsService from '#lib/services/tools'
import type { McpServer } from '#lib/types/mcp'
import type { Tool } from '#lib/types/tool'
import { goto, invalidate } from '$app/navigation'
import LayoutHost from './LayoutHost.svelte'

// The layout's sidebar never hits the network; the service layer is a
// spy.
vi.mock('#lib/services/mcp', () => ({
	createMcpServer: vi.fn(),
	updateMcpServer: vi.fn(),
	deleteMcpServer: vi.fn()
}))

vi.mock('#lib/services/tools', () => ({
	toggleTool: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	invalidate: vi.fn(),
	goto: vi.fn()
}))

const { routeState, paramsState, urlState } = vi.hoisted(() => ({
	routeState: { id: '/(app)/plugins' } as { id: string },
	paramsState: {} as Record<string, string>,
	urlState: { pathname: '/plugins' }
}))

vi.mock('$app/state', () => ({
	page: {
		get route() {
			return routeState
		},
		get params() {
			return paramsState
		},
		get url() {
			return urlState
		}
	}
}))

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

const healthy: McpServer = {
	id: 'notes-mcp',
	name: 'Notes MCP',
	transport: 'http',
	url: 'http://127.0.0.1:3333/mcp',
	headerKeys: ['Authorization'],
	enabled: true,
	toolCount: 1,
	catalogState: 'active',
	allowPrivateNetwork: true,
	allowPlaintext: true,
	lastError: undefined
}

const disabledServer: McpServer = {
	...healthy,
	id: 'off-mcp',
	name: 'Off MCP',
	enabled: false
}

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

describe('plugins layout sidebar structure', () => {
	it('links the Plugins item back to the plugins index', async () => {
		render(LayoutHost, { servers: [healthy] })

		const link = page.getByRole('link', { name: 'Plugins' })
		await expect.element(link).toBeVisible()
		await expect.element(link).toHaveAttribute('href', '/plugins')
	})

	it('opens the add dialog from the footer button', async () => {
		render(LayoutHost, { servers: [] })

		await page.getByRole('button', { name: 'Add MCP server' }).click()

		await expect
			.element(page.getByRole('dialog', { name: 'Add MCP server' }))
			.toBeVisible()
	})

	it('links each installed row to its server page', async () => {
		render(LayoutHost, { servers: [healthy] })

		const link = page.getByRole('link', { name: 'Notes MCP' })
		await expect.element(link).toBeVisible()
		await expect.element(link).toHaveAttribute('href', '/plugins/mcp/notes-mcp')
	})

	it('the search pill filters only matching installed rows', async () => {
		render(LayoutHost, { servers: [healthy, disabledServer] })

		const input = page.getByRole('searchbox', {
			name: 'Search installed'
		})
		await input.fill('Notes')
		await expect
			.element(page.getByRole('link', { name: 'Notes MCP', exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByRole('link', { name: 'Off MCP', exact: true }))
			.not.toBeInTheDocument()

		await input.fill('')
		await expect
			.element(page.getByRole('link', { name: 'Off MCP', exact: true }))
			.toBeVisible()
	})

	it('renders the Plugins and Skills placeholders with the Installed group', async () => {
		render(LayoutHost, { servers: [healthy] })

		await expect
			.element(page.getByText('Plugins', { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByText('Skills', { exact: true }))
			.toBeVisible()
		await expect.element(page.getByText('Installed')).toBeVisible()
		await expect.element(page.getByText('Notes MCP')).toBeVisible()
	})

	it('states the empty case instead of a blank group', async () => {
		render(LayoutHost, { servers: [] })

		await expect.element(page.getByText('Nothing installed yet.')).toBeVisible()
	})

	it('renders a failed load as an error line', async () => {
		render(LayoutHost, {
			servers: [],
			serversError: 'Failed to load MCP servers'
		})

		await expect
			.element(page.getByText('Failed to load MCP servers'))
			.toBeVisible()
	})

	it('dims a disabled server row', async () => {
		render(LayoutHost, { servers: [healthy, disabledServer] })

		await expect
			.element(page.getByRole('link', { name: 'Off MCP', exact: true }))
			.toHaveClass(/opacity-60/)
		await expect
			.element(page.getByRole('link', { name: 'Notes MCP', exact: true }))
			.not.toHaveClass(/opacity-60/)
	})
})

describe('plugins layout sidebar row actions', () => {
	it('disables an enabled server through the patch endpoint', async () => {
		render(LayoutHost, { servers: [healthy] })

		await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
		await page.getByRole('menuitem', { name: 'Disable' }).click()

		expect(mcpService.updateMcpServer).toHaveBeenCalledWith('notes-mcp', {
			enabled: false
		})
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})

	it('offers Enable, not Disable, on a switched-off server', async () => {
		render(LayoutHost, { servers: [disabledServer] })

		await page.getByRole('button', { name: 'Actions for Off MCP' }).click()
		await expect
			.element(page.getByRole('menuitem', { name: 'Enable' }))
			.toBeVisible()
	})

	it('deletes only after the confirmation dialog', async () => {
		render(LayoutHost, { servers: [healthy] })

		await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
		await page.getByRole('menuitem', { name: 'Delete' }).click()

		const dialog = page.getByRole('alertdialog', { name: 'Delete Notes MCP?' })
		await expect.element(dialog).toBeVisible()
		expect(mcpService.deleteMcpServer).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Delete server' }).click()
		expect(mcpService.deleteMcpServer).toHaveBeenCalledWith('notes-mcp')
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})
	it('leaves for the index when the open server is deleted from the sidebar', async () => {
		urlState.pathname = '/plugins/mcp/notes-mcp'
		routeState.id = '/(app)/plugins/mcp/[id]'
		paramsState.id = 'notes-mcp'
		try {
			render(LayoutHost, { servers: [healthy] })

			await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
			await page.getByRole('menuitem', { name: 'Delete' }).click()
			await page.getByRole('button', { name: 'Delete server' }).click()

			await vi.waitFor(() =>
				expect(mcpService.deleteMcpServer).toHaveBeenCalledWith('notes-mcp')
			)
			await vi.waitFor(() => expect(goto).toHaveBeenCalledWith('/plugins'))
		} finally {
			// The urlState/routeState/paramsState mocks are shared across
			// the file: restore the defaults so later tests start from
			// the index.
			urlState.pathname = '/plugins'
			routeState.id = '/(app)/plugins'
			delete paramsState.id
		}
	})

	it('shows builtin rows with the same link and dimming, without Delete', async () => {
		render(LayoutHost, { servers: [healthy], tools: [builtin] })

		const link = page.getByRole('link', { name: 'DuckDuckGo Search' })
		await expect.element(link).toBeVisible()
		await expect
			.element(link)
			.toHaveAttribute('href', '/plugins/builtin/duckduckgo_search')

		await page
			.getByRole('button', { name: 'Actions for DuckDuckGo Search' })
			.click()
		await expect
			.element(page.getByRole('menuitem', { name: 'Disable' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('menuitem', { name: 'Delete' }))
			.not.toBeInTheDocument()
	})

	it('gates a builtin through the tool toggle', async () => {
		vi.mocked(toolsService.toggleTool).mockResolvedValueOnce({
			...builtin,
			enabled: false
		})
		render(LayoutHost, { tools: [builtin] })

		await page
			.getByRole('button', { name: 'Actions for DuckDuckGo Search' })
			.click()
		await page.getByRole('menuitem', { name: 'Disable' }).click()

		expect(toolsService.toggleTool).toHaveBeenCalledWith('duckduckgo_search', {
			enabled: false
		})
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})

	it('surfaces a failed action as an error line', async () => {
		vi.mocked(mcpService.updateMcpServer).mockRejectedValueOnce(
			new Error('boom')
		)
		render(LayoutHost, { servers: [healthy] })

		await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
		await page.getByRole('menuitem', { name: 'Disable' }).click()

		await expect.element(page.getByText('boom')).toBeVisible()
	})
})
