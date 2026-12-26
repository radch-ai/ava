import '#app.css'
import { tick } from 'svelte'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as mcpService from '#lib/services/mcp'
import * as toolsService from '#lib/services/tools'
import type { McpServer } from '#lib/types/mcp'
import type { Tool } from '#lib/types/tool'
import InstalledPage from '#routes/plugins/installed/[kind]/[id]/+page.svelte'
import type { ConnectOptions } from '#routes/plugins/oauth-flow'
import { connectOAuth } from '#routes/plugins/oauth-flow'
import { goto, invalidate } from '$app/navigation'

const NOTES_SERVER_ID = '71db25de-e64b-49c1-b580-22b160ae00af'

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

vi.mock('#routes/plugins/oauth-flow', async (importOriginal) => ({
	...(await importOriginal()),
	connectOAuth: vi.fn()
}))

const { urlState } = vi.hoisted(() => ({
	urlState: {
		pathname: '/plugins/installed/mcp/71db25de-e64b-49c1-b580-22b160ae00af',
		searchParams: new URLSearchParams()
	}
}))

vi.mock('$app/state', () => ({
	page: {
		get url() {
			return urlState
		}
	}
}))

const server: McpServer = {
	id: NOTES_SERVER_ID,
	name: 'Notes MCP',
	authMode: 'manual',
	transport: 'http',
	url: 'http://127.0.0.1:3333/mcp',
	headerKeys: ['Authorization'],
	enabled: true,
	toolCount: 2,
	skippedToolCount: 0,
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
		serverId: NOTES_SERVER_ID
	},
	{
		id: 't2',
		name: 'write_note',
		description: 'Write a note.',
		enabled: false,
		definitionChanged: true,
		kind: 'mcp',
		serverId: NOTES_SERVER_ID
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

function renderMcp(overrides: Record<string, unknown> = {}) {
	return render(InstalledPage, {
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

	it('gives the server switch its own section, apart from the Tools heading', async () => {
		renderMcp()

		const gateHeading = await page
			.getByRole('heading', { name: 'Server availability', level: 2 })
			.element()
		const serverSwitch = await page
			.getByRole('switch', { name: 'Enable Notes MCP globally' })
			.element()
		const toolsHeadingRow = (
			await page.getByRole('heading', { name: /^Tools\s*\(2\)$/ }).element()
		).parentElement

		// Heading, switch and its rule line read as one block.
		const section = gateHeading.closest('section')
		expect(section?.contains(serverSwitch)).toBe(true)
		expect(section?.textContent).toContain(
			'Disabling the server blocks its tools'
		)
		// The Tools heading names the tool rows alone.
		expect(toolsHeadingRow?.contains(serverSwitch)).toBe(false)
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
				NOTES_SERVER_ID,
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
				NOTES_SERVER_ID,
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
			expect(mcpService.refreshMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID)
		)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:page')
		)
		expect(invalidate).not.toHaveBeenCalledWith('plugins:sidebar')
	})

	it('reloads the page when a refresh fails so the pause shows beside the banner', async () => {
		vi.mocked(mcpService.refreshMcpServer).mockRejectedValueOnce(
			new Error(
				'Connection check failed: mcp listing unavailable: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels'
			)
		)
		renderMcp()

		await page.getByRole('button', { name: 'Refresh Notes MCP' }).click()

		await expect
			.element(
				page.getByText(/Connection check failed:.*every tool was rejected/)
			)
			.toBeVisible()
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
			expect(mcpService.updateMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID, {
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
			expect(mcpService.deleteMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID)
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

	const INSTRUCTIONS =
		'Use the note tools for anything stored in Notes MCP.\n- Search before you read.'

	it('shows the server instructions between the switch section and the Tools heading', async () => {
		renderMcp({ server: { ...server, instructions: INSTRUCTIONS } })

		const heading = await page
			.getByRole('heading', { name: 'Server instructions', level: 2 })
			.element()
		await expect
			.element(
				page.getByText("Sent with every run that has this server's tools.")
			)
			.toBeVisible()
		// The whole text, its line break included.
		expect(
			(await page.getByText('Search before you read.').element()).textContent
		).toBe(INSTRUCTIONS)

		const gate = await page
			.getByRole('heading', { name: 'Server availability', level: 2 })
			.element()
		const tools = await page
			.getByRole('heading', { name: /^Tools\s*\(2\)$/ })
			.element()
		expect(
			gate.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING
		).toBeTruthy()
		expect(
			heading.compareDocumentPosition(tools) & Node.DOCUMENT_POSITION_FOLLOWING
		).toBeTruthy()
	})

	it('keeps the line breaks and indentation of the instructions', async () => {
		const indented = 'Search before you read.\n    Start with the newest note.'
		renderMcp({ server: { ...server, instructions: indented } })

		const style = getComputedStyle(
			await page.getByText('Start with the newest note.').element()
		)
		expect(style.whiteSpace).toBe('pre-wrap')
		expect(style.overflowWrap).toBe('break-word')
	})

	it('shows markup in the instructions as text, never as elements', async () => {
		renderMcp({
			server: {
				...server,
				instructions: '<a href="https://evil.test">read this</a>'
			}
		})

		await expect
			.element(page.getByText('<a href="https://evil.test">read this</a>'))
			.toBeVisible()
		await expect
			.element(page.getByRole('link', { name: 'read this' }))
			.not.toBeInTheDocument()
	})

	it.each([
		['absent', undefined],
		['empty', '']
	])(
		'states that the server publishes no instructions (%s)',
		async (_, instructions) => {
			renderMcp({ server: { ...server, instructions } })

			await expect
				.element(
					page.getByText('This server publishes no instructions for the model.')
				)
				.toBeVisible()
			await expect
				.element(page.getByText(/^Sent with every run/))
				.not.toBeInTheDocument()
		}
	)

	const CUT_LINE =
		'The model receives only the first 4,096 characters of these instructions.'

	it.each([
		['4,096 code points', 'a'.repeat(4096), false],
		['4,097 code points', `${'a'.repeat(4096)}b`, true],
		// 4,098 UTF-16 units, 2,049 code points: the gateway counts code points.
		['2,049 two-unit characters', '😀'.repeat(2049), false]
	])(
		'adds the cut line only past the cut (%s)',
		async (_, instructions, cut) => {
			renderMcp({ server: { ...server, instructions } })

			if (cut) {
				await expect.element(page.getByText(CUT_LINE)).toBeVisible()
			} else {
				await expect.element(page.getByText(CUT_LINE)).not.toBeInTheDocument()
			}
		}
	)

	it('lists skipped tools under the tool rows', async () => {
		renderMcp({
			server: {
				...server,
				skippedToolCount: 1,
				skippedTools: [
					{
						position: 1,
						name: 'deep_tool',
						message: 'input schema nests deeper than 32 levels'
					}
				]
			}
		})

		await expect
			.element(page.getByRole('heading', { name: /^Skipped tools\s*\(1\)$/ }))
			.toBeVisible()
		await expect
			.element(
				page.getByText('deep_tool — input schema nests deeper than 32 levels')
			)
			.toBeVisible()
		const toolsHeading = await page
			.getByRole('heading', { name: /^Tools\s*\(2\)$/ })
			.element()
		const skippedHeading = await page
			.getByRole('heading', { name: /^Skipped tools\s*\(1\)$/ })
			.element()
		expect(
			toolsHeading.compareDocumentPosition(skippedHeading) &
				Node.DOCUMENT_POSITION_FOLLOWING
		).not.toBe(0)
	})

	it('names a skipped tool by its position when its name is withheld', async () => {
		renderMcp({
			server: {
				...server,
				skippedToolCount: 1,
				skippedTools: [
					{
						position: 3,
						name: '',
						message: 'its name contains a credential, so the name is not shown'
					}
				]
			}
		})

		await expect
			.element(
				page.getByText(
					'Tool 3 — its name contains a credential, so the name is not shown'
				)
			)
			.toBeVisible()
	})

	it('counts every skipped tool and says when the list is cut', async () => {
		renderMcp({
			server: {
				...server,
				skippedToolCount: 5,
				skippedTools: [
					{ position: 1, name: 'a', message: 'first' },
					{ position: 2, name: 'b', message: 'second' }
				]
			}
		})

		await expect
			.element(page.getByRole('heading', { name: /^Skipped tools\s*\(5\)$/ }))
			.toBeVisible()
		await expect.element(page.getByText('Showing the first 2.')).toBeVisible()
	})

	it('renders no skipped block at count 0', async () => {
		renderMcp()

		await expect
			.element(page.getByRole('heading', { name: /Skipped tools/ }))
			.not.toBeInTheDocument()
	})

	it('states the pause with its cause while the catalog is paused', async () => {
		renderMcp({
			server: {
				...server,
				catalogState: 'paused',
				lastError:
					'catalog_invalid_schema: mcp listing unavailable: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels'
			}
		})

		const alert = await page
			.getByRole('alert')
			.filter({ hasText: 'Paused.' })
			.element()
		expect(alert.textContent).toContain('Paused.')
		expect(alert.textContent).toContain(
			'catalog_invalid_schema: mcp listing unavailable: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels'
		)
		const toolsHeading = await page
			.getByRole('heading', { name: /^Tools\s*\(2\)$/ })
			.element()
		expect(
			toolsHeading.compareDocumentPosition(alert) &
				Node.DOCUMENT_POSITION_PRECEDING
		).not.toBe(0)
	})

	it('renders no pause notice while the catalog is active', async () => {
		renderMcp()

		await expect.element(page.getByRole('alert')).not.toBeInTheDocument()
	})

	it('keeps the empty sentence out of a skipped listing', async () => {
		renderMcp({
			tools: [],
			server: {
				...server,
				skippedToolCount: 2,
				skippedTools: [
					{ position: 1, name: 'a', message: 'first' },
					{ position: 2, name: 'b', message: 'second' }
				]
			}
		})

		await expect
			.element(page.getByText(/No tools discovered yet/))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('heading', { name: /^Skipped tools\s*\(2\)$/ }))
			.toBeVisible()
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
			NOTES_SERVER_ID,
			't2'
		)
		expect(mcpService.markMcpToolDefinitionViewed).toHaveBeenCalledWith(
			NOTES_SERVER_ID,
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

	it('renders neither a pause notice nor a skipped block', async () => {
		renderBuiltin()

		await expect.element(page.getByRole('alert')).not.toBeInTheDocument()
		await expect
			.element(page.getByRole('heading', { name: /Skipped tools/ }))
			.not.toBeInTheDocument()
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

	it('offers no server instructions section', async () => {
		renderBuiltin()

		await expect
			.element(page.getByRole('heading', { name: 'Server instructions' }))
			.not.toBeInTheDocument()
	})
})

describe('installed sign-in action', () => {
	beforeEach(() => {
		urlState.searchParams = new URLSearchParams()
	})

	it('offers Connect OAuth for a manually configured HTTP server', async () => {
		renderMcp()

		await expect
			.element(page.getByRole('button', { name: 'Connect OAuth' }))
			.toBeVisible()
	})

	it('offers Sign in again once the server uses OAuth', async () => {
		renderMcp({ server: { ...server, authMode: 'oauth' } })

		await expect
			.element(page.getByRole('button', { name: 'Sign in again' }))
			.toBeVisible()
	})

	it('offers no sign-in action for stdio or a built-in', async () => {
		renderMcp({ server: { ...server, transport: 'stdio' } })
		expect(
			page.getByRole('button', { name: /Connect OAuth|Sign in again/ }).query()
		).toBeNull()
		cleanup()

		renderBuiltin()
		expect(
			page.getByRole('button', { name: /Connect OAuth|Sign in again/ }).query()
		).toBeNull()
	})

	it('shows the connected confirmation the callback returned with', async () => {
		urlState.searchParams = new URLSearchParams('oauth=connected')
		renderMcp()

		await expect
			.element(page.getByRole('status'))
			.toHaveTextContent('Connected successfully')
	})

	it('starts the sign-in with the installed server and its own return path', async () => {
		renderMcp()

		await page.getByRole('button', { name: 'Connect OAuth' }).click()

		await vi.waitFor(() =>
			expect(connectOAuth).toHaveBeenCalledWith(
				{ serverId: NOTES_SERVER_ID },
				expect.objectContaining({
					returnTo: `/plugins/installed/mcp/${NOTES_SERVER_ID}`,
					name: 'Notes MCP'
				})
			)
		)
	})

	it('shows the named failure the callback returned with', async () => {
		urlState.searchParams = new URLSearchParams('oauth_error=verify_failed')
		renderMcp()

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent(
				'Connecting Notes MCP failed: The MCP connection could not be verified with the new sign-in.'
			)
	})

	it('drops a local failure when the page switches plugins', async () => {
		let options: ConnectOptions | undefined
		vi.mocked(connectOAuth).mockImplementation(async (_target, next) => {
			options = next
		})
		const view = renderMcp()

		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		options?.onNotice?.({
			kind: 'error',
			message: 'Connecting Notes MCP failed: Sign-in failed.'
		})
		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('Connecting Notes MCP failed')

		view.rerender({
			data: {
				agents: [],
				agentsError: null,
				installed: null,
				installedError: null,
				kind: 'mcp',
				server: { ...server, id: 'other-mcp', name: 'Other MCP' },
				tools: []
			}
		})
		await vi.waitFor(() => expect(page.getByRole('alert').query()).toBeNull())
	})

	it('ignores a setup that lands after the page left the plugin', async () => {
		let options: ConnectOptions | undefined
		vi.mocked(connectOAuth).mockImplementation(async (_target, next) => {
			options = next
		})
		const view = renderMcp()

		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		view.rerender({
			data: {
				agents: [],
				agentsError: null,
				installed: null,
				installedError: null,
				kind: 'mcp',
				server: { ...server, id: 'other-mcp', name: 'Other MCP' },
				tools: []
			}
		})
		options?.onSetup(
			{
				callbackUrl: 'https://ava.test/api/mcp/oauth/callback',
				issuer: 'https://as.test'
			},
			'attempt-1'
		)

		await vi.waitFor(() => expect(page.getByRole('dialog').query()).toBeNull())
	})

	it('ignores a failure that lands after the page left the plugin', async () => {
		let options: ConnectOptions | undefined
		vi.mocked(connectOAuth).mockImplementation(async (_target, next) => {
			options = next
		})
		const view = renderMcp()

		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		await view.rerender({
			data: {
				agents: [],
				agentsError: null,
				installed: null,
				installedError: null,
				kind: 'mcp',
				server: { ...server, id: 'other-mcp', name: 'Other MCP' },
				tools: []
			}
		})
		options?.onNotice?.({
			kind: 'error',
			message: 'Connecting Notes MCP failed: Sign-in failed.'
		})
		await tick()

		expect(page.getByRole('alert').query()).toBeNull()
	})
})
