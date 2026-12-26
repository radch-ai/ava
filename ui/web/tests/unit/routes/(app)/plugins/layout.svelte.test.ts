import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as mcpService from '#lib/services/mcp'
import * as toolsService from '#lib/services/tools'
import type {
	GetInstalledResponse,
	InstalledServerRef,
	InstalledToolRef
} from '#lib/types/installed'
import { goto, invalidate } from '$app/navigation'
import LayoutHost from './LayoutHost.svelte'

const NOTES_SERVER_ID = '71db25de-e64b-49c1-b580-22b160ae00af'
const OFF_SERVER_ID = 'd67985ae-af5d-40da-aec8-c9a5377c9252'

// The layout's sidebar never hits the network; the service layer is a
// spy. Its data is the lean installed listing: id, name, switch.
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
	routeState: { id: '/(app)/plugins/catalog' } as { id: string },
	paramsState: {} as Record<string, string>,
	urlState: { pathname: '/plugins/catalog' }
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

const healthy: InstalledServerRef = {
	id: NOTES_SERVER_ID,
	name: 'Notes MCP',
	enabled: true
}

const disabledServer: InstalledServerRef = {
	id: OFF_SERVER_ID,
	name: 'Off MCP',
	enabled: false
}

const builtin: InstalledToolRef = {
	id: 'duckduckgo_search',
	name: 'DuckDuckGo Search',
	enabled: true
}

function listing(
	servers: InstalledServerRef[] = [],
	builtinTools: InstalledToolRef[] = []
): GetInstalledResponse {
	return { servers, builtinTools }
}

const installedRoute = '/(app)/plugins/installed/[kind]/[id]'

afterEach(() => {
	cleanup()
	vi.clearAllMocks()
})

describe('plugins layout sidebar structure', () => {
	it('links the Plugins item back to the catalog', async () => {
		render(LayoutHost, { installed: listing() })

		const link = page.getByRole('link', { name: 'Plugins' })
		await expect.element(link).toBeVisible()
		await expect.element(link).toHaveAttribute('href', '/plugins/catalog')
	})

	it('opens the add dialog from the footer button', async () => {
		render(LayoutHost, { installed: listing() })

		await page.getByRole('button', { name: 'Add MCP server' }).click()

		await expect
			.element(page.getByRole('dialog', { name: 'Add MCP server' }))
			.toBeVisible()
	})

	it('links each installed row to its kind-addressed page', async () => {
		render(LayoutHost, { installed: listing([healthy]) })

		const link = page.getByRole('link', { name: 'Notes MCP' })
		await expect.element(link).toBeVisible()
		await expect
			.element(link)
			.toHaveAttribute('href', `/plugins/installed/mcp/${NOTES_SERVER_ID}`)
	})

	it('the search pill filters only matching installed rows', async () => {
		render(LayoutHost, {
			installed: listing([healthy, disabledServer])
		})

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
		render(LayoutHost, { installed: listing([healthy]) })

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
		render(LayoutHost, { installed: listing() })

		await expect.element(page.getByText('Nothing installed yet.')).toBeVisible()
	})

	it('renders a failed load as an error line', async () => {
		render(LayoutHost, {
			installedError: 'Failed to load installed plugins'
		})

		await expect
			.element(page.getByText('Failed to load installed plugins'))
			.toBeVisible()
	})

	it('dims a disabled server row', async () => {
		render(LayoutHost, {
			installed: listing([healthy, disabledServer])
		})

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
		render(LayoutHost, { installed: listing([healthy]) })

		await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
		await page.getByRole('menuitem', { name: 'Disable' }).click()

		expect(mcpService.updateMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID, {
			enabled: false
		})
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
		// No detail page is open here: the page scope stays untouched.
		expect(invalidate).not.toHaveBeenCalledWith('plugins:page')
	})

	it('also refreshes an open detail page when its own row is toggled', async () => {
		routeState.id = installedRoute
		urlState.pathname = `/plugins/installed/mcp/${NOTES_SERVER_ID}`
		paramsState.kind = 'mcp'
		paramsState.id = NOTES_SERVER_ID
		try {
			render(LayoutHost, { installed: listing([healthy]) })

			await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
			await page.getByRole('menuitem', { name: 'Disable' }).click()

			await vi.waitFor(() =>
				expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
			)
			await vi.waitFor(() =>
				expect(invalidate).toHaveBeenCalledWith('plugins:page')
			)
		} finally {
			routeState.id = '/(app)/plugins/catalog'
			urlState.pathname = '/plugins/catalog'
			delete paramsState.kind
			delete paramsState.id
		}
	})

	it('offers Enable, not Disable, on a switched-off server', async () => {
		render(LayoutHost, { installed: listing([disabledServer]) })

		await page.getByRole('button', { name: 'Actions for Off MCP' }).click()
		await expect
			.element(page.getByRole('menuitem', { name: 'Enable' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('menuitem', { name: 'Disable' }))
			.not.toBeInTheDocument()
	})

	it('deletes only after the confirmation dialog', async () => {
		render(LayoutHost, { installed: listing([healthy]) })

		await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
		await page.getByRole('menuitem', { name: 'Delete' }).click()

		const dialog = page.getByRole('alertdialog', { name: 'Delete Notes MCP?' })
		await expect.element(dialog).toBeVisible()
		expect(mcpService.deleteMcpServer).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Delete server' }).click()
		expect(mcpService.deleteMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID)
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
	})

	it('leaves for the index when the open server is deleted from the sidebar', async () => {
		routeState.id = installedRoute
		urlState.pathname = `/plugins/installed/mcp/${NOTES_SERVER_ID}`
		paramsState.kind = 'mcp'
		paramsState.id = NOTES_SERVER_ID
		try {
			render(LayoutHost, { installed: listing([healthy]) })

			await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
			await page.getByRole('menuitem', { name: 'Delete' }).click()
			await page.getByRole('button', { name: 'Delete server' }).click()

			await vi.waitFor(() =>
				expect(mcpService.deleteMcpServer).toHaveBeenCalledWith(NOTES_SERVER_ID)
			)
			await vi.waitFor(() =>
				expect(goto).toHaveBeenCalledWith('/plugins/catalog')
			)
		} finally {
			// The urlState/routeState/paramsState mocks are shared across
			// the file: restore the defaults so later tests start from
			// the index.
			routeState.id = '/(app)/plugins/catalog'
			urlState.pathname = '/plugins/catalog'
			delete paramsState.kind
			delete paramsState.id
		}
	})

	it('shows builtin rows with the same link and dimming, without Delete', async () => {
		render(LayoutHost, { installed: listing([healthy], [builtin]) })

		const link = page.getByRole('link', { name: 'DuckDuckGo Search' })
		await expect.element(link).toBeVisible()
		await expect
			.element(link)
			.toHaveAttribute('href', '/plugins/installed/builtin/duckduckgo_search')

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
			id: 'duckduckgo_search',
			name: 'DuckDuckGo Search',
			description: 'Search the web.',
			enabled: false,
			definitionChanged: false,
			kind: 'builtin'
		})
		render(LayoutHost, { installed: listing([], [builtin]) })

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
		render(LayoutHost, { installed: listing([healthy]) })

		await page.getByRole('button', { name: 'Actions for Notes MCP' }).click()
		await page.getByRole('menuitem', { name: 'Disable' }).click()

		await expect.element(page.getByText('boom')).toBeVisible()
	})
})
