import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as mcpService from '#lib/services/mcp'
import * as toolsService from '#lib/services/tools'
import type { McpServer } from '#lib/types/mcp'
import type { Tool } from '#lib/types/tool'
import ServerPage from '#routes/plugins/mcp/[id]/+page.svelte'
import { goto, invalidate } from '$app/navigation'

// The detail page's own surfaces: the flat tools list and the
// prefilled form. Tool switches go through the shared queue; the
// service layer is a spy.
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

function renderPage(overrides: Record<string, unknown> = {}): void {
	render(ServerPage, {
		data: {
			agents: [],
			agentsError: null,
			servers: [server],
			serversError: null,
			server,
			tools,
			toolsError: null,
			...overrides
		}
	})
}

afterEach(() => {
	cleanup()
	vi.clearAllMocks()
})

describe('server detail page', () => {
	it('renders the server name, the tools counter, and flat tool rows with switches', async () => {
		renderPage()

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
		renderPage()

		await page.getByRole('button', { name: 'Edit Notes MCP' }).click()

		await expect
			.element(page.getByRole('dialog', { name: 'Edit MCP server' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('textbox', { name: 'Name', exact: true }))
			.toHaveValue('Notes MCP')
	})

	it('flips a tool switch through the toggle endpoint', async () => {
		renderPage()

		await page
			.getByRole('switch', { name: 'Enable write_note globally' })
			.click()

		await vi.waitFor(() =>
			expect(toolsService.toggleTool).toHaveBeenCalledWith('t2', {
				enabled: true
			})
		)
	})

	it('refreshes the server from the header icon', async () => {
		renderPage()

		await page.getByRole('button', { name: 'Refresh Notes MCP' }).click()

		await vi.waitFor(() =>
			expect(mcpService.refreshMcpServer).toHaveBeenCalledWith('notes-mcp')
		)
	})

	it('flips the server enable switch through the patch endpoint', async () => {
		vi.mocked(mcpService.updateMcpServer).mockResolvedValueOnce({
			server: { ...server, enabled: false },
			tools: []
		})
		renderPage()

		await page
			.getByRole('switch', { name: 'Enable Notes MCP globally' })
			.click()

		await vi.waitFor(() =>
			expect(mcpService.updateMcpServer).toHaveBeenCalledWith('notes-mcp', {
				enabled: false
			})
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})

	it('deletes from the header trash after confirmation and leaves', async () => {
		renderPage()

		await page.getByRole('button', { name: 'Delete Notes MCP' }).click()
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

	it('renders a failed tools load as an error banner', async () => {
		renderPage({ tools: [], toolsError: 'Failed to load tools' })

		await expect.element(page.getByText('Failed to load tools')).toBeVisible()
	})

	it('states the empty case when no tools are discovered', async () => {
		renderPage({ tools: [] })

		await expect
			.element(page.getByText(/No tools discovered yet/))
			.toBeVisible()
	})
})

describe('definition inspection', () => {
	const definition = {
		definitionJson: '{"inputSchema":{"type":"object"}}'
	}

	it('offers Show definition under every tool row, red only on changed', async () => {
		renderPage()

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
		renderPage()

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
		renderPage()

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
		renderPage()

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
