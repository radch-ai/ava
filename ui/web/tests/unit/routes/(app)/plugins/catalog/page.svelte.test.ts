import { HTTPError } from 'ky'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import { getCatalogInstall, getCatalogServers } from '#lib/services/catalog'
import { createMcpServer } from '#lib/services/mcp'
import type { CatalogInstallTemplate, CatalogServer } from '#lib/types/catalog'
import type { McpServerWithToolsResponse } from '#lib/types/mcp'
import PluginsPage from '#routes/plugins/catalog/+page.svelte'
import { invalidate, snapshot } from '$app/navigation'
import GridHost from './GridHost.svelte'

const SAVED_SERVER_ID = '972f1d36-c54b-485d-bdf5-26bd29ac43d4'

// The page never hits the network: both service layers are spies.
vi.mock('#lib/services/mcp', () => ({
	createMcpServer: vi.fn(),
	updateMcpServer: vi.fn(),
	deleteMcpServer: vi.fn()
}))

vi.mock('#lib/services/catalog', () => ({
	getCatalogServers: vi.fn(),
	getCatalogInstall: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	invalidate: vi.fn(),
	snapshot: vi.fn(),
	goto: vi.fn()
}))

vi.mock('$app/paths', () => ({
	resolve: (path: string) => path.replace(/^\/\(app\)/, '')
}))

const page1: CatalogServer[] = [
	{
		name: 'io.demo/alpha',
		title: 'Alpha',
		description: 'First entry.',
		iconUrl: 'https://icons.example/alpha.png'
	},
	{
		name: 'io.demo/beta',
		title: 'Beta',
		description: 'Second entry.'
	}
]

const page2: CatalogServer[] = [
	{
		name: 'io.demo/gamma',
		title: 'Gamma',
		description: 'Third entry.'
	}
]

const searchHit: CatalogServer[] = [
	{
		name: 'io.demo/x-match',
		title: 'X Match',
		description: 'The search result.'
	}
]

const registryRows: CatalogServer[] = [
	{
		name: 'io.registry/omega',
		title: 'Omega',
		description: 'A registry-only entry.'
	}
]

const httpTemplate: CatalogInstallTemplate = {
	name: 'io.demo/alpha',
	installName: 'Alpha',
	transports: ['http'],
	remote: {
		url: 'https://alpha.example/mcp',
		headerNames: ['Authorization']
	}
}

function mockPage(servers: CatalogServer[], nextCursor = '') {
	vi.mocked(getCatalogServers).mockResolvedValue({ servers, nextCursor })
}

function mockLastCall(): {
	source?: string
	search?: string
	cursor?: string
	limit?: number
} {
	return vi.mocked(getCatalogServers).mock.calls.at(-1)?.[0] ?? {}
}

function mockSaved(): McpServerWithToolsResponse {
	return {
		server: {
			id: SAVED_SERVER_ID,
			name: 'Alpha',
			authMode: 'manual',
			transport: 'http',
			url: 'https://alpha.example/mcp',
			enabled: true,
			toolCount: 0,
			skippedToolCount: 0,
			catalogState: 'active',
			allowPrivateNetwork: false,
			allowPlaintext: false
		},
		tools: []
	}
}

const searchBox = () => page.getByPlaceholder(/Search catalog/)

describe('plugins catalog page', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	afterEach(() => {
		cleanup()
	})

	it('opens on Featured page 1 with its own header', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)

		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		await expect.element(page.getByText('Beta', { exact: true })).toBeVisible()
		expect(getCatalogServers).toHaveBeenCalledTimes(1)
		expect(getCatalogServers).toHaveBeenCalledWith(
			expect.objectContaining({ source: 'featured', limit: 20 })
		)
		await expect
			.element(page.getByRole('button', { name: 'Featured', exact: true }))
			.toHaveAttribute('aria-pressed', 'true')
		await expect
			.element(page.getByRole('heading', { name: 'Featured' }))
			.toBeVisible()
		await expect
			.element(page.getByText(/hand-picked starting point/))
			.toBeVisible()
		await expect.element(page.getByText('Page 1')).toBeVisible()
	})

	it('pages forward and back through cursors', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		mockPage(page2, '')
		await page.getByRole('button', { name: 'Next' }).click()
		await expect.element(page.getByText('Gamma', { exact: true })).toBeVisible()
		expect(getCatalogServers).toHaveBeenLastCalledWith(
			expect.objectContaining({ cursor: 'c1', limit: 20 })
		)
		await expect
			.element(page.getByRole('button', { name: 'Next' }))
			.not.toBeEnabled()
		await expect
			.element(page.getByRole('button', { name: 'Previous' }))
			.toBeEnabled()

		mockPage(page1, 'c1')
		await page.getByRole('button', { name: 'Previous' }).click()
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		expect(mockLastCall().cursor).toBeUndefined()
	})

	it('debounces search into a cursorless page-1 fetch', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		mockPage(searchHit, '')
		await searchBox().fill('git')
		await expect
			.element(page.getByText('X Match', { exact: true }))
			.toBeVisible()

		expect(getCatalogServers).toHaveBeenLastCalledWith(
			expect.objectContaining({ search: 'git', limit: 20 })
		)
		expect(mockLastCall().cursor).toBeUndefined()
	})

	it('restarts cursorless from a later page when the query changes', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		mockPage(page2, '')
		await page.getByRole('button', { name: 'Next' }).click()
		await expect.element(page.getByText('Gamma', { exact: true })).toBeVisible()

		mockPage(searchHit, '')
		await searchBox().fill('git')
		await expect
			.element(page.getByText('X Match', { exact: true }))
			.toBeVisible()

		expect(mockLastCall()).toMatchObject({ search: 'git', limit: 20 })
		expect(mockLastCall().cursor).toBeUndefined()
		await expect.element(page.getByText('Page 1')).toBeVisible()
	})

	it('switches sources while a search debounce is still pending', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		vi.useFakeTimers()
		try {
			await searchBox().fill('git')
			mockPage(registryRows, '')
			await page.getByRole('button', { name: 'MCP Registry' }).click()
			await expect
				.element(page.getByText('Omega', { exact: true }))
				.toBeVisible()

			// Run out the debounce window: still exactly two calls — the
			// open and the switch — neither carrying a search.
			vi.advanceTimersByTime(300)
			const calls = vi.mocked(getCatalogServers).mock.calls
			expect(calls).toHaveLength(2)
			expect(mockLastCall()).toMatchObject({ source: 'registry', limit: 20 })
			expect(calls.every((c) => c[0]?.search === undefined)).toBe(true)
		} finally {
			vi.useRealTimers()
		}
	})

	it('keeps the current page for searches under 3 chars', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		await searchBox().fill('gi')
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		expect(getCatalogServers).toHaveBeenCalledTimes(1)
	})

	it('shows the error with Retry and refetches on click', async () => {
		vi.mocked(getCatalogServers).mockRejectedValueOnce(new Error('boom'))
		mockPage(page1, 'c1')
		render(PluginsPage)

		await expect.element(page.getByText('boom')).toBeVisible()
		await page.getByRole('button', { name: 'Retry' }).click()
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		expect(getCatalogServers).toHaveBeenCalledTimes(2)
	})

	it('keeps the pager disabled while an error is shown', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		vi.mocked(getCatalogServers).mockRejectedValueOnce(new Error('boom'))
		await page.getByRole('button', { name: 'Next' }).click()
		await expect.element(page.getByText('boom')).toBeVisible()

		await expect
			.element(page.getByRole('button', { name: 'Previous' }))
			.not.toBeEnabled()
		await expect
			.element(page.getByRole('button', { name: 'Next' }))
			.not.toBeEnabled()
	})

	it('reports an empty page', async () => {
		mockPage([], '')
		render(PluginsPage)

		await expect.element(page.getByText('No results')).toBeVisible()
	})

	it('ignores a stale page resolving after a newer search', async () => {
		const open = Promise.withResolvers<{
			servers: CatalogServer[]
			nextCursor: string
		}>()
		const search = Promise.withResolvers<{
			servers: CatalogServer[]
			nextCursor: string
		}>()
		vi.mocked(getCatalogServers)
			.mockImplementationOnce(() => open.promise)
			.mockImplementationOnce(() => search.promise)
		render(PluginsPage)
		await searchBox().fill('git')

		search.resolve({ servers: searchHit, nextCursor: '' })
		await expect
			.element(page.getByText('X Match', { exact: true }))
			.toBeVisible()

		open.resolve({ servers: page1, nextCursor: 'c1' })
		// The stale page must not take over: the search's rows stay,
		// and its cursorless page keeps Next disabled.
		await expect
			.element(page.getByText('X Match', { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Next' }))
			.not.toBeEnabled()
	})

	it('switches sources with a full reset', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		// Page into cursor territory first: the switch must not carry
		// any of it over.
		mockPage(page2, '')
		await page.getByRole('button', { name: 'Next' }).click()
		await expect.element(page.getByText('Gamma', { exact: true })).toBeVisible()

		const registryFetch = Promise.withResolvers<{
			servers: CatalogServer[]
			nextCursor: string
		}>()
		vi.mocked(getCatalogServers).mockImplementationOnce(
			() => registryFetch.promise
		)
		await page.getByRole('button', { name: 'MCP Registry' }).click()
		// The old source's rows drop synchronously on switch.
		expect(document.body.textContent ?? '').not.toContain('Gamma')
		registryFetch.resolve({ servers: registryRows, nextCursor: '' })
		await expect.element(page.getByText('Omega', { exact: true })).toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: 'MCP Registry' }))
			.toBeVisible()
		await expect
			.element(page.getByText(/published to the official registry/))
			.toBeVisible()
		expect(mockLastCall()).toMatchObject({ source: 'registry' })
		expect(mockLastCall().cursor).toBeUndefined()
		expect(mockLastCall().search).toBeUndefined()
		await expect.element(page.getByText('Page 1')).toBeVisible()

		// Clicking the active source is a no-op, not a refetch.
		const calls = vi.mocked(getCatalogServers).mock.calls.length
		await page.getByRole('button', { name: 'MCP Registry' }).click()
		expect(vi.mocked(getCatalogServers).mock.calls.length).toBe(calls)

		mockPage(page1, 'c1')
		await page.getByRole('button', { name: 'Featured', exact: true }).click()
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		expect(mockLastCall()).toMatchObject({ source: 'featured' })
	})

	it('clears the search box when switching sources', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		mockPage(searchHit, '')
		await searchBox().fill('git')
		await expect
			.element(page.getByText('X Match', { exact: true }))
			.toBeVisible()

		mockPage(registryRows, '')
		await page.getByRole('button', { name: 'MCP Registry' }).click()
		await expect.element(page.getByText('Omega', { exact: true })).toBeVisible()
		const input = document.querySelector(
			'input[aria-label="Search catalog"]'
		) as HTMLInputElement
		expect(input.value).toBe('')
		expect(mockLastCall().search).toBeUndefined()
	})

	it('ignores a stale page resolving after a source switch', async () => {
		const featured = Promise.withResolvers<{
			servers: CatalogServer[]
			nextCursor: string
		}>()
		vi.mocked(getCatalogServers).mockImplementationOnce(() => featured.promise)
		render(PluginsPage)

		mockPage(registryRows, '')
		await page.getByRole('button', { name: 'MCP Registry' }).click()
		await expect.element(page.getByText('Omega', { exact: true })).toBeVisible()

		featured.resolve({ servers: page1, nextCursor: 'c1' })
		await expect.element(page.getByText('Omega', { exact: true })).toBeVisible()
	})

	it('resolves the template and opens the prefilled setup dialog', async () => {
		mockPage(page1, 'c1')
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		await page.getByRole('button', { name: 'Add Alpha' }).click()

		expect(getCatalogInstall).toHaveBeenCalledExactlyOnceWith('io.demo/alpha')
		await expect.element(page.getByLabelText('Name')).toHaveValue('Alpha')
		await expect
			.element(page.getByLabelText('URL'))
			.toHaveValue('https://alpha.example/mcp')
		await expect
			.element(page.getByLabelText(/Headers — KEY: VALUE per line/))
			.toHaveValue('Authorization: ')
	})

	it('reports a failed template lookup above the browsable rows', async () => {
		mockPage(page1, 'c1')
		vi.mocked(getCatalogInstall).mockRejectedValue(new Error('boom'))
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		await page.getByRole('button', { name: 'Add Beta' }).click()

		await expect.element(page.getByRole('alert')).toHaveTextContent('boom')
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		await expect.element(page.getByLabelText('Name')).not.toBeInTheDocument()
	})

	it('keeps the browsing state when the setup dialog is cancelled', async () => {
		mockPage(page1, 'c1')
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		const calls = vi.mocked(getCatalogServers).mock.calls.length

		await page.getByRole('button', { name: 'Add Alpha' }).click()
		await expect.element(page.getByLabelText('Name')).toHaveValue('Alpha')
		await page.getByRole('button', { name: 'Cancel' }).click()

		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		expect(vi.mocked(getCatalogServers).mock.calls.length).toBe(calls)
		expect(createMcpServer).not.toHaveBeenCalled()
	})

	it('invalidates the installed listing after a successful catalog save', async () => {
		mockPage(page1, 'c1')
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		vi.mocked(createMcpServer).mockResolvedValue(mockSaved())
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		await page.getByRole('button', { name: 'Add Alpha' }).click()
		await expect.element(page.getByLabelText('Name')).toHaveValue('Alpha')
		await page
			.getByLabelText(/Headers — KEY: VALUE per line/)
			.fill('Authorization: token')
		await page.getByRole('button', { name: 'Add server' }).click()

		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
		)
		expect(createMcpServer).toHaveBeenCalledWith(
			expect.objectContaining({
				name: 'Alpha',
				url: 'https://alpha.example/mcp',
				headers: { Authorization: 'token' }
			})
		)
	})

	it('a synchronous restore suppresses the first paint fetch', async () => {
		render(PluginsPage)

		// Back into this history entry restores before the deferred first
		// paint runs: the restored listing must stand, with no refetch.
		const config = vi.mocked(snapshot).mock.calls.at(-1)?.[0]
		const restore = config?.restore as ((view: unknown) => void) | undefined
		restore?.({
			source: 'registry',
			search: 'omega',
			appliedSearch: 'omega',
			page: 1,
			cursors: ['f:20'],
			servers: registryRows,
			nextCursor: '',
			scrollTop: 0
		})

		await expect.element(page.getByText('Omega', { exact: true })).toBeVisible()
		// Drain the page's zero-delay first-paint task: the restore must
		// have stood it down. This is an ordering yield, not a guessed
		// duration — the deferred callback runs at the next macrotask.
		const { promise, resolve } = Promise.withResolvers<void>()
		setTimeout(resolve, 0)
		await promise
		expect(getCatalogServers).not.toHaveBeenCalled()
	})

	it('restores a captured browsing view without refetching', async () => {
		mockPage(page1, 'c1')
		render(PluginsPage)
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()

		// The page registers one snapshot; its restore is what Back into
		// this history entry runs. Restored rows win over any fetch.
		const config = vi.mocked(snapshot).mock.calls.at(-1)?.[0]
		const restore = config?.restore as ((view: unknown) => void) | undefined
		restore?.({
			source: 'registry',
			search: 'omega',
			appliedSearch: 'omega',
			page: 1,
			cursors: ['f:20'],
			servers: registryRows,
			nextCursor: '',
			scrollTop: 0
		})

		await expect.element(page.getByText('Omega', { exact: true })).toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'MCP Registry' }))
			.toHaveAttribute('aria-pressed', 'true')
		expect(getCatalogServers).toHaveBeenCalledTimes(1)
	})
})

describe('catalog sign-in actions', () => {
	it('offers Connect only when the entry proves sign-in support', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				},
				{ name: 'io.demo/beta', title: 'Beta', description: 'B.' }
			],
			nextCursor: ''
		})
		render(GridHost, { connect: vi.fn() })

		await expect
			.element(page.getByRole('button', { name: 'Connect Alpha' }))
			.toBeVisible()
		expect(
			page.getByRole('button', { name: 'Connect Beta' }).query()
		).toBeNull()
	})

	it('disables both actions while the sign-in starts', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		let resolveConnect: () => void = () => {}
		const connect = vi.fn(
			() =>
				new Promise<void>((resolve) => {
					resolveConnect = resolve
				})
		)
		render(GridHost, { connect })

		await page.getByRole('button', { name: 'Connect Alpha' }).click()

		await expect
			.element(page.getByRole('button', { name: 'Add Alpha' }))
			.toBeDisabled()
		await expect
			.element(page.getByRole('button', { name: 'Connect Alpha' }))
			.toBeDisabled()
		resolveConnect()
		await expect
			.element(page.getByRole('button', { name: 'Connect Alpha' }))
			.toBeEnabled()
	})

	// A taken prefix is the dialog's: the Add form opens prefilled, with
	// the conflict as its banner, and submits as a sign-in instead.
	it('opens the prefilled Add dialog when the prefix is taken', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		const conflict = new HTTPError(
			new Response(null, { status: 409 }),
			new Request('https://x.example/api/mcp/oauth/prepare'),
			{} as never
		)
		conflict.message =
			'Another server already uses the tool prefix "Alpha". Change the name.'
		render(GridHost, { connect: vi.fn().mockRejectedValue(conflict) })

		await page.getByRole('button', { name: 'Connect Alpha' }).click()

		expect(getCatalogInstall).toHaveBeenCalledExactlyOnceWith('io.demo/alpha')
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.toBeVisible()
		await expect.element(page.getByLabelText('Name')).toHaveValue('Alpha')
		await expect
			.element(
				page.getByText(
					'Another server already uses the tool prefix "Alpha". Change the name.'
				)
			)
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Sign in and connect' }))
			.toBeVisible()
	})

	it('keeps the conflict dialog open on a failed sign-in without refetching', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		vi.mocked(getCatalogInstall).mockClear()
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		const conflict = new HTTPError(
			new Response(null, { status: 409 }),
			new Request('https://x.example/api/mcp/oauth/prepare'),
			{} as never
		)
		conflict.message =
			'Another server already uses the tool prefix "Alpha". Change the name.'
		const signIn = vi
			.fn()
			.mockRejectedValue(new Error('The sign-in provider refused the request'))
		render(GridHost, {
			connect: vi.fn().mockRejectedValue(conflict),
			signIn
		})

		await page.getByRole('button', { name: 'Connect Alpha' }).click()
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.toBeVisible()
		await page.getByLabelText('Name').fill('Alpha Renamed')
		await page.getByRole('button', { name: 'Sign in and connect' }).click()

		await expect
			.element(page.getByText('The sign-in provider refused the request'))
			.toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.toBeVisible()
		await expect
			.element(page.getByLabelText('Name'))
			.toHaveValue('Alpha Renamed')
		expect(signIn).toHaveBeenCalledTimes(1)
		expect(getCatalogInstall).toHaveBeenCalledExactlyOnceWith('io.demo/alpha')
	})

	it('keeps a second prefix conflict in the dialog banner without refetching', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		vi.mocked(getCatalogInstall).mockClear()
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		const firstConflict = new HTTPError(
			new Response(null, { status: 409 }),
			new Request('https://x.example/api/mcp/oauth/prepare'),
			{} as never
		)
		firstConflict.message =
			'Another server already uses the tool prefix "Alpha". Change the name.'
		const secondConflict = new HTTPError(
			new Response(null, { status: 409 }),
			new Request('https://x.example/api/mcp/oauth/prepare'),
			{} as never
		)
		secondConflict.message =
			'Another server already uses the tool prefix "Alpha2". Change the name.'
		render(GridHost, {
			connect: vi.fn().mockRejectedValue(firstConflict),
			signIn: vi.fn().mockRejectedValue(secondConflict)
		})

		await page.getByRole('button', { name: 'Connect Alpha' }).click()
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.toBeVisible()
		await page.getByLabelText('Name').fill('Alpha2')
		await page.getByRole('button', { name: 'Sign in and connect' }).click()

		await expect
			.element(
				page.getByText(
					'Another server already uses the tool prefix "Alpha2". Change the name.'
				)
			)
			.toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.toBeVisible()
		await expect.element(page.getByLabelText('Name')).toHaveValue('Alpha2')
		expect(getCatalogInstall).toHaveBeenCalledExactlyOnceWith('io.demo/alpha')
	})

	it('ignores a late prefix conflict after the grid view changed', async () => {
		mockPage([
			{
				name: 'io.demo/alpha',
				title: 'Alpha',
				description: 'A.',
				oauthSupported: true
			}
		])
		vi.mocked(getCatalogInstall).mockClear()
		vi.mocked(getCatalogInstall).mockResolvedValue(httpTemplate)
		const pending = Promise.withResolvers<void>()
		const connect = vi.fn(async () => {
			await pending.promise
			const conflict = new HTTPError(
				new Response(null, { status: 409 }),
				new Request('https://x.example/api/mcp/oauth/prepare'),
				{} as never
			)
			conflict.message =
				'Another server already uses the tool prefix "Alpha". Change the name.'
			throw conflict
		})
		render(GridHost, { connect })

		await page.getByRole('button', { name: 'Connect Alpha' }).click()
		await expect
			.element(page.getByRole('button', { name: 'Connect Alpha' }))
			.toBeDisabled()
		await page.getByRole('button', { name: 'MCP Registry' }).click()
		await expect
			.element(page.getByRole('heading', { name: 'MCP Registry' }))
			.toBeVisible()
		await page.getByRole('button', { name: 'Featured', exact: true }).click()
		await expect.element(page.getByText('Alpha', { exact: true })).toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Connect Alpha' }))
			.toBeDisabled()

		pending.resolve()
		await expect
			.element(page.getByRole('button', { name: 'Connect Alpha' }))
			.toBeEnabled()
		expect(getCatalogInstall).not.toHaveBeenCalled()
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.not.toBeInTheDocument()
	})

	it('reports a failed template lookup from a conflicted Connect above the grid', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		vi.mocked(getCatalogInstall).mockRejectedValue(new Error('registry down'))
		const conflict = new HTTPError(
			new Response(null, { status: 409 }),
			new Request('https://x.example/api/mcp/oauth/prepare'),
			{} as never
		)
		render(GridHost, { connect: vi.fn().mockRejectedValue(conflict) })

		await page.getByRole('button', { name: 'Connect Alpha' }).click()

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('registry down')
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.not.toBeInTheDocument()
	})

	it('leaves a non-conflict failure to the banner', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		vi.mocked(getCatalogInstall).mockClear()
		render(GridHost, { connect: vi.fn().mockRejectedValue(new Error('boom')) })

		await page.getByRole('button', { name: 'Connect Alpha' }).click()

		await vi.waitFor(() => expect(getCatalogInstall).not.toHaveBeenCalled())
		await expect
			.element(page.getByRole('heading', { name: 'Connect MCP server' }))
			.not.toBeInTheDocument()
	})

	it('starts the shared flow with the entry and the catalog return path', async () => {
		vi.mocked(getCatalogServers).mockResolvedValue({
			servers: [
				{
					name: 'io.demo/alpha',
					title: 'Alpha',
					description: 'A.',
					oauthSupported: true
				}
			],
			nextCursor: ''
		})
		const connect = vi.fn()
		render(GridHost, { connect })

		await page.getByRole('button', { name: 'Connect Alpha' }).click()

		await vi.waitFor(() =>
			expect(connect).toHaveBeenCalledWith(
				{ catalogName: 'io.demo/alpha' },
				'Alpha',
				'/plugins/catalog'
			)
		)
	})
})
