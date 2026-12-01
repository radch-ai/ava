import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import { getCatalogInstall } from '#lib/services/catalog'
import { createMcpServer } from '#lib/services/mcp'
import type {
	CatalogInstallTemplate,
	CatalogServerDetail
} from '#lib/types/catalog'
import type { McpServerWithToolsResponse } from '#lib/types/mcp'
import CatalogDetailPage from '#routes/plugins/catalog/[slugid]/+page.svelte'
import { goto, invalidate } from '$app/navigation'

vi.mock('#lib/services/catalog', () => ({
	getCatalogServer: vi.fn(),
	getCatalogInstall: vi.fn()
}))

vi.mock('#lib/services/mcp', () => ({
	createMcpServer: vi.fn(),
	updateMcpServer: vi.fn(),
	deleteMcpServer: vi.fn()
}))

vi.mock('$app/navigation', () => ({
	goto: vi.fn(),
	invalidate: vi.fn()
}))

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

const detail: CatalogServerDetail = {
	name: 'io.github.upstash/context7',
	title: 'Context7',
	description: 'Up-to-date code documentation for libraries and frameworks.',
	transports: ['http'],
	repositoryUrl: 'https://github.com/upstash/context7',
	websiteUrl: 'https://context7.com',
	iconUrl: 'https://context7.com/icon.png',
	version: '2.1.0'
}

const template: CatalogInstallTemplate = {
	name: detail.name,
	title: 'Context7',
	transports: ['http'],
	remote: {
		url: 'https://mcp.context7.com/mcp',
		headerNames: ['Authorization']
	}
}

function renderDetail(value: CatalogServerDetail = detail) {
	render(CatalogDetailPage, {
		data: {
			detail: value,
			agents: [],
			agentsError: null,
			installed: null,
			installedError: null
		}
	})
}

function saved(): McpServerWithToolsResponse {
	return {
		server: {
			id: 'context7',
			name: 'Context7',
			transport: 'http',
			url: 'https://mcp.context7.com/mcp',
			enabled: true,
			toolCount: 0,
			catalogState: 'active',
			allowPrivateNetwork: false,
			allowPlaintext: false,
			catalog: detail
		},
		tools: []
	}
}

const addButton = () => page.getByRole('button', { name: 'Add plugin' })

describe('catalog plugin detail page', () => {
	afterEach(() => {
		cleanup()
	})

	it('renders identity, description and supported information', async () => {
		renderDetail()

		await expect
			.element(page.getByRole('heading', { name: 'Context7' }))
			.toBeVisible()
		await expect
			.element(page.getByText('Up-to-date code documentation'))
			.toBeVisible()
		await expect.element(page.getByText('Registry name')).toBeVisible()
		await expect.element(page.getByText('Catalog version')).toBeVisible()
		await expect.element(page.getByText('2.1.0')).toBeVisible()
		await expect
			.element(page.getByRole('link', { name: 'Open Website in a new tab' }))
			.toHaveAttribute('href', 'https://context7.com')
		await expect
			.element(page.getByRole('link', { name: 'Open Source in a new tab' }))
			.toHaveAttribute('href', 'https://github.com/upstash/context7')
	})

	it('omits unsupported facts and the entire Tools section', async () => {
		renderDetail({ name: 'io.demo/minimal', transports: [] })

		await expect
			.element(page.getByRole('heading', { name: 'io.demo/minimal' }))
			.toBeVisible()
		await expect.element(page.getByText('Publisher namespace')).toBeVisible()
		// No published description, version or destinations: no rows.
		await expect
			.element(page.getByRole('heading', { name: 'Description' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByText('Catalog version'))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('heading', { name: 'Information' }))
			.toBeVisible()
		// Catalog details never list tools: nothing discovered, nothing
		// to manage.
		await expect
			.element(page.getByRole('heading', { name: /^Tools/ }))
			.not.toBeInTheDocument()
		expect(document.querySelector('[role="switch"]')).toBeNull()
	})

	it('resolves the template and opens the prefilled setup dialog', async () => {
		vi.mocked(getCatalogInstall).mockResolvedValue(template)
		renderDetail()

		await addButton().click()

		expect(getCatalogInstall).toHaveBeenCalledExactlyOnceWith(detail.name)
		await expect.element(page.getByLabelText('Name')).toHaveValue('Context7')
		await expect
			.element(page.getByLabelText('URL'))
			.toHaveValue('https://mcp.context7.com/mcp')
	})

	it('reports a failed template lookup without opening a draft', async () => {
		vi.mocked(getCatalogInstall).mockRejectedValue(new Error('boom'))
		renderDetail()

		await addButton().click()

		await expect.element(page.getByRole('alert')).toHaveTextContent('boom')
		await expect.element(page.getByLabelText('Name')).not.toBeInTheDocument()
	})

	it('keeps the detail view untouched when the setup dialog is cancelled', async () => {
		vi.mocked(getCatalogInstall).mockResolvedValue(template)
		renderDetail()

		await addButton().click()
		await expect.element(page.getByLabelText('Name')).toHaveValue('Context7')
		await page.getByRole('button', { name: 'Cancel' }).click()

		await expect
			.element(page.getByRole('heading', { name: 'Context7' }))
			.toBeVisible()
		expect(createMcpServer).not.toHaveBeenCalled()
		expect(goto).not.toHaveBeenCalled()
	})

	it('saves with the catalog name and lands on the new installed page', async () => {
		vi.mocked(getCatalogInstall).mockResolvedValue(template)
		vi.mocked(createMcpServer).mockResolvedValue(saved())
		renderDetail()

		await addButton().click()
		await expect.element(page.getByLabelText('Name')).toHaveValue('Context7')
		await page
			.getByLabelText(/Headers — KEY: VALUE per line/)
			.fill('Authorization: token')
		await page.getByRole('button', { name: 'Add server' }).click()

		await vi.waitFor(() =>
			expect(createMcpServer).toHaveBeenCalledWith(
				expect.objectContaining({
					name: 'Context7',
					url: 'https://mcp.context7.com/mcp',
					catalogName: detail.name
				})
			)
		)
		await vi.waitFor(() =>
			expect(goto).toHaveBeenCalledWith('/plugins/installed/mcp/context7')
		)
		expect(invalidate).toHaveBeenCalledWith('plugins:sidebar')
	})
})
