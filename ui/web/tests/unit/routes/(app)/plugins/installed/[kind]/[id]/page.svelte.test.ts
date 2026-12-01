import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as mcpService from '#lib/services/mcp'
import * as toolsService from '#lib/services/tools'
import type { McpServer } from '#lib/types/mcp'
import type { Tool } from '#lib/types/tool'
import InstalledPage from '#routes/plugins/installed/[kind]/[id]/+page.svelte'
import { goto, invalidate } from '$app/navigation'

// One merged installed page, two kinds: the load fetched the row, this
// component renders it and owns only the actions. The service layer is a
// spy.

vi.mock('#lib/services/tools', () => ({
	toggleTool: vi.fn()
}))

vi.mock('#lib/services/mcp', () => ({
	refreshMcpServer: vi.fn(),
	createMcpServer: vi.fn(),
	updateMcpServer: vi.fn(),
	deleteMcpServer: vi.fn(),
	getMcpToolDefinition: vi.fn(),
	markMcpToolDefinitionViewed: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	goto: vi.fn(),
	invalidate: vi.fn()
}))

const server: McpServer = {
	id: 'notes-mcp',
	name: 'Notes MCP',
	transport: 'http',
	url: 'http://127.0.0.1:3333/mcp',
	headerKeys: ['Authorization'],
	enabled: true,
	toolCount: 2,
	catalogState: 'active',
	allowPrivateNetwork: true,
	allowPlaintext: true,
	lastError: undefined
}

const tools: Tool[] = [
	{
		id: 't1',
		name: 'read_note',
		description: 'Read one note by id.',
		enabled: true,
		definitionChanged: false,
		kind: 'mcp',
		serverId: 'notes-mcp'
	},
	{
		id: 't2',
		name: 'write_note',
		description: 'Write a note.',
		enabled: false,
		definitionChanged: true,
		kind: 'mcp',
		serverId: 'notes-mcp'
	}
]

const builtin: Tool = {
	id: 'duckduckgo_search',
	name: 'DuckDuckGo Search',
	description: 'Search the web.',
	enabled: true,
	definitionChanged: false,
	kind: 'builtin'
}

function renderMcp(overrides: Record<string, unknown> = {}): void {
	render(InstalledPage, {
		data: {
			agents: [],
			agentsError: null,
			installed: null,
			installedError: null,
			kind: 'mcp',
			server,
			tools,
			...overrides
		}
	})
}

function renderBuiltin(overrides: Record<string, unknown> = {}): void {
	render(InstalledPage, {
		data: {
			agents: [],
			agentsError: null,
			installed: null,
			installedError: null,
			kind: 'builtin',
			tool: builtin,
			...overrides
		}
	})
}

afterEach(() => {
	cleanup()
	vi.clearAllMocks()
})

describe('installed MCP page', () => {
	it('renders the server name, the tools counter, and flat tool rows with switches', async () => {
		renderMcp()

		await expect
			.element(page.getByRole('heading', { name: 'Notes MCP' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: /^Tools\s*\(2\)$/ }))
			.toBeVisible()
		await expect.element(page.getByText('read_note')).toBeVisible()
		await expect.element(page.getByText('Read one note by id.')).toBeVisible()
		const on = page.getByRole('switch', { name: 'Enable read_note globally' })
		const off = page.getByRole('switch', {
			name: 'Enable write_note globally'
		})
		await expect.element(on).toBeVisible()
		await expect.element(off).toBeVisible()
	})

	it('opens the edit dialog prefilled from the server row', async () => {
		renderMcp()

		await page.getByRole('button', { name: 'Edit Notes MCP' }).click()

		await expect
			.element(page.getByRole('dialog', { name: 'Edit MCP server' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('textbox', { name: 'Name', exact: true }))
			.toHaveValue('Notes MCP')
	})

	it('renames through the edit dialog, refreshing both scopes', async () => {
		vi.mocked(mcpService.updateMcpServer).mockResolvedValueOnce({
			server: { ...server, name: 'Renamed Notes' },
			tools: []
		})
		renderMcp()

		await page.getByRole('button', { name: 'Edit Notes MCP' }).click()
		await page
			.getByRole('textbox', { name: 'Name', exact: true })
			.fill('Renamed Notes')
		await page.getByRole('button', { name: 'Save changes' }).click()

		await vi.waitFor(() =>
			expect(mcpService.updateMcpServer).toHaveBeenCalledWith(
				'notes-mcp',
				expect.objectContaining({ name: 'Renamed Notes' })
			)
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})

	it('saves a config-only edit, refreshing only the page', async () => {
		vi.mocked(mcpService.updateMcpServer).mockResolvedValueOnce({
			server: { ...server },
			tools: []
		})
		renderMcp()

		await page.getByRole('button', { name: 'Edit Notes MCP' }).click()
		await page
			.getByRole('textbox', { name: 'Per-call timeout (ms, optional)' })
			.fill('5000')
		await page.getByRole('button', { name: 'Save changes' }).click()

		await vi.waitFor(() =>
			expect(mcpService.updateMcpServer).toHaveBeenCalledWith(
				'notes-mcp',
				expect.objectContaining({ timeoutMs: 5000 })
			)
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		// The name on the lean row did not change: nothing the sidebar
		// renders changed, so it keeps its cached listing.
		expect(invalidate).not.toHaveBeenCalledWith('plugins:sidebar')
	})

	it('flips a tool switch through the toggle endpoint, refreshing only the page', async () => {
		vi.mocked(toolsService.toggleTool).mockResolvedValueOnce({
			...tools[1],
			enabled: true
		})
		renderMcp()

		await page
			.getByRole('switch', { name: 'Enable write_note globally' })
			.click()

		await vi.waitFor(() =>
			expect(toolsService.toggleTool).toHaveBeenCalledWith('t2', {
				enabled: true
			})
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		// The sidebar carries no MCP tool rows: nothing there changed.
		expect(invalidate).not.toHaveBeenCalledWith('plugins:sidebar')
	})

	it('refreshes the server from the header icon, leaving the sidebar alone', async () => {
		renderMcp()

		await page.getByRole('button', { name: 'Refresh Notes MCP' }).click()

		await vi.waitFor(() =>
			expect(mcpService.refreshMcpServer).toHaveBeenCalledWith('notes-mcp')
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		expect(invalidate).not.toHaveBeenCalledWith('plugins:sidebar')
	})

	it('flips the server enable switch through the patch endpoint, refreshing both scopes', async () => {
		vi.mocked(mcpService.updateMcpServer).mockResolvedValueOnce({
			server: { ...server, enabled: false },
			tools: []
		})
		renderMcp()

		await page
			.getByRole('switch', { name: 'Enable Notes MCP globally' })
			.click()

		await vi.waitFor(() =>
			expect(mcpService.updateMcpServer).toHaveBeenCalledWith('notes-mcp', {
				enabled: false
			})
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})

	it('deletes from the header Remove after confirmation and leaves', async () => {
		renderMcp()

		await page.getByRole('button', { name: 'Remove' }).click()
		const dialog = page.getByRole('alertdialog', {
			name: 'Delete Notes MCP?'
		})
		await expect.element(dialog).toBeVisible()
		expect(mcpService.deleteMcpServer).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Delete server' }).click()
		await vi.waitFor(() =>
			expect(mcpService.deleteMcpServer).toHaveBeenCalledWith('notes-mcp')
		)
		await vi.waitFor(() => expect(goto).toHaveBeenCalled())
	})

	it('states the empty case when no tools are discovered', async () => {
		renderMcp({ tools: [] })

		await expect
			.element(page.getByText(/No tools discovered yet/))
			.toBeVisible()
	})

	it('renders the installation snapshot without owning the local identity', async () => {
		renderMcp({
			server: {
				...server,
				name: 'Renamed GitHub',
				catalog: {
					name: 'io.github.github/github-mcp-server',
					title: 'GitHub',
					description: 'Repos, issues and pull requests.',
					transports: ['http'],
					repositoryUrl: 'https://github.com/github/github-mcp-server',
					websiteUrl: 'https://github.com',
					version: '0.9.0'
				}
			}
		})

		await expect
			.element(page.getByRole('heading', { name: 'Renamed GitHub' }))
			.toBeVisible()
		await expect
			.element(page.getByText('Repos, issues and pull requests.'))
			.toBeVisible()
		await expect.element(page.getByText('Catalog version')).toBeVisible()
		await expect.element(page.getByText('0.9.0')).toBeVisible()
		await expect
			.element(page.getByRole('link', { name: 'Open Source in a new tab' }))
			.toHaveAttribute('href', 'https://github.com/github/github-mcp-server')
		await expect
			.element(page.getByRole('button', { name: 'Remove' }))
			.toBeVisible()
	})

	it('shows no guessed catalog facts for a manual server', async () => {
		renderMcp()

		await expect
			.element(page.getByRole('heading', { name: 'Notes MCP' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: 'Description' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByText('Catalog version'))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('link', { name: 'Open Source in a new tab' }))
			.not.toBeInTheDocument()
	})
})

describe('definition inspection', () => {
	const definition = {
		definitionJson: '{"inputSchema":{"type":"object"}}'
	}

	it('offers Show definition under every tool row, red only on changed', async () => {
		renderMcp()

		const changed = page.getByRole('button', {
			name: 'Show write_note definition'
		})
		const seen = page.getByRole('button', {
			name: 'Show read_note definition'
		})
		await expect.element(changed).toHaveClass(/text-destructive/)
		await expect.element(seen).not.toHaveClass(/text-destructive/)
	})

	it('opens the stored definition and records the view, clearing red', async () => {
		vi.mocked(mcpService.getMcpToolDefinition).mockResolvedValue(definition)
		renderMcp()

		await page
			.getByRole('button', { name: 'Show write_note definition' })
			.click()

		await expect.element(page.getByRole('dialog')).toBeVisible()
		await expect.element(page.getByText('"type": "object"')).toBeVisible()

		expect(mcpService.getMcpToolDefinition).toHaveBeenCalledWith(
			'notes-mcp',
			't2'
		)
		expect(mcpService.markMcpToolDefinitionViewed).toHaveBeenCalledWith(
			'notes-mcp',
			't2'
		)
		await expect
			.element(page.getByRole('button', { name: 'Show write_note definition' }))
			.not.toHaveClass(/text-destructive/)
	})

	it('a failed load keeps the flag red and shows the error', async () => {
		vi.mocked(mcpService.getMcpToolDefinition).mockRejectedValueOnce(
			new Error('boom')
		)
		renderMcp()

		await page
			.getByRole('button', { name: 'Show write_note definition' })
			.click()

		await expect.element(page.getByText('boom')).toBeVisible()
		expect(mcpService.markMcpToolDefinitionViewed).not.toHaveBeenCalled()
		await expect
			.element(page.getByRole('button', { name: 'Show write_note definition' }))
			.toHaveClass(/text-destructive/)
	})

	it('a failed view record keeps the flag red and the definition shown', async () => {
		vi.mocked(mcpService.getMcpToolDefinition).mockResolvedValue(definition)
		vi.mocked(mcpService.markMcpToolDefinitionViewed).mockRejectedValueOnce(
			new Error('429')
		)
		renderMcp()

		await page
			.getByRole('button', { name: 'Show write_note definition' })
			.click()

		await expect.element(page.getByRole('dialog')).toBeVisible()
		await expect.element(page.getByText('"type": "object"')).toBeVisible()
		await expect
			.element(page.getByText(/Changed since you last viewed it/))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Show write_note definition' }))
			.toHaveClass(/text-destructive/)
	})
})

describe('installed built-in page', () => {
	it('renders the tool name, description, gate switch and its type row', async () => {
		renderBuiltin()

		await expect
			.element(
				page.getByRole('heading', { name: 'DuckDuckGo Search', level: 1 })
			)
			.toBeVisible()
		await expect.element(page.getByText(/Search the web/).first()).toBeVisible()
		await expect
			.element(
				page.getByRole('switch', {
					name: 'Enable DuckDuckGo Search globally'
				})
			)
			.toBeVisible()
		await expect.element(page.getByText('Built-in')).toBeVisible()
	})

	it('offers no server management actions and no definition inspection', async () => {
		renderBuiltin()

		await expect
			.element(page.getByRole('button', { name: 'Remove' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: /^Edit/ }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: /^Refresh/ }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: /Show .* definition/ }))
			.not.toBeInTheDocument()
	})

	it('gates through the tool toggle, refreshing the page and the sidebar', async () => {
		vi.mocked(toolsService.toggleTool).mockResolvedValueOnce({
			...builtin,
			enabled: false
		})

		renderBuiltin()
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
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})
})
