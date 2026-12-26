import type { McpServerWithToolsResponse } from '#lib/types/mcp'
import { startMcpFixture } from '../fixtures/mcp-server'
import { expect, test } from '../setup/fixtures'

/**
 * The Plugins catalog: the index renders the embedded Featured snapshot
 * (offline-safe), pages and searches without touching the Installed
 * sidebar, keeps entries non-interactive except their +, and hands + to
 * the existing MCP setup dialog.
 *
 * Registry browsing, detail and install lookups resolve against the owned
 * registry stub started by `just test-ui-e2e`.
 */
test.describe('plugins catalog', () => {
	test('browses the featured snapshot with offline paging', async ({
		page
	}) => {
		await page.goto('/plugins')

		await expect(page).toHaveURL(/\/plugins\/catalog$/)

		await expect(
			page.getByRole('heading', { name: 'Featured', exact: true })
		).toBeVisible()
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)
		await expect(page.getByText('Page 1')).toBeVisible()

		await page.getByRole('button', { name: 'Next' }).click()
		await expect(page.getByText('Page 2')).toBeVisible()
		// Page two's count pins the whole snapshot: the embedded curated 26.
		await expect(entries).toHaveCount(6)
		// The pager's disabled-at-the-end rules are unit-covered; here the
		// back edge proves cursor history survived the forward step.
		await expect(page.getByRole('button', { name: 'Previous' })).toBeEnabled()

		await page.getByRole('button', { name: 'Previous' }).click()
		await expect(page.getByText('Page 1')).toBeVisible()
	})

	test('searches the catalog independently of installed', async ({ page }) => {
		await page.goto('/plugins/catalog')
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)

		// Search the curated registry names; one row survives.
		const search = page.getByLabel('Search catalog')
		await search.fill('context')
		await expect(entries).toHaveCount(1)

		await search.fill('')
		await expect(entries).toHaveCount(20)
	})

	test('links each entry to its detail page and keeps + independent', async ({
		page
	}) => {
		await page.goto('/plugins/catalog')
		const first = page.locator('[data-catalog-entry]').first()
		await expect(first).toBeVisible()

		// The identity block is a link; the trailing + is a sibling
		// control, so adding never navigates.
		await expect(first.getByRole('link')).toHaveCount(1)
		await expect(first.getByRole('button', { name: /^Add / })).toHaveCount(1)
		await expect(first.getByRole('link')).toHaveAttribute(
			'href',
			/\/plugins\/catalog\/[A-Za-z0-9_-]+$/
		)
	})

	test('opens the prefilled setup dialog and keeps browsing on cancel', async ({
		page
	}) => {
		await page.goto('/plugins/catalog')
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)

		// The first row's + prefills the shared setup dialog from the
		// curated GitHub entry's install template. A Featured row may also
		// offer Connect, so the Add action is named.
		await entries.first().getByRole('button', { name: /^Add / }).click()
		await expect(page.getByLabel('Name')).toHaveValue('GitHub')
		await expect(page.getByLabel('URL')).toHaveValue(
			'http://127.0.0.1:3520/mcp'
		)

		await page.getByRole('button', { name: 'Cancel' }).click()
		await expect(page.getByLabel('Name')).toBeHidden()
		await expect(entries).toHaveCount(20)
		await expect(page.getByText('Page 1')).toBeVisible()
	})

	test('switches to the registry listing', async ({ page }) => {
		await page.goto('/plugins/catalog')
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(20)

		await page.getByRole('button', { name: 'MCP Registry' }).click()
		await expect(
			page.getByRole('heading', { name: 'MCP Registry' })
		).toBeVisible()
		await expect(
			page.locator('[data-catalog-entry]').getByText('GitHub', { exact: true })
		).toBeVisible()
		await expect(page.getByText('Page 1')).toBeVisible()

		await page.getByRole('button', { name: 'Featured', exact: true }).click()
		await expect(
			page.getByRole('heading', { name: 'Featured', exact: true })
		).toBeVisible()
	})
})

// Detail lookups resolve against the owned registry stub.
test.describe('catalog plugin detail', () => {
	test('links from a row and restores browsing on Back', async ({ page }) => {
		await page.goto('/plugins/catalog')
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(20)
		await page.getByRole('button', { name: 'Next' }).click()
		await expect(page.getByText('Page 2')).toBeVisible()

		const link = page.locator('[data-catalog-entry]').first().getByRole('link')
		await link.click()

		// The detail page is its own route: identity, information, and no
		// Tools section (nothing is installed from here).
		await expect(page).toHaveURL(/\/plugins\/catalog\/[A-Za-z0-9_-]+/)
		await expect(page.getByText('Catalog version')).toBeVisible()
		await expect(page.getByRole('heading', { name: /^Tools/ })).toHaveCount(0)
		await expect(page.getByRole('switch')).toHaveCount(0)

		await page.goBack()
		await expect(page.getByText('Page 2')).toBeVisible()
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(6)
	})

	test('loads a detail URL directly', async ({ page }) => {
		await page.goto('/plugins/catalog')
		const link = page.locator('[data-catalog-entry]').first().getByRole('link')
		const title = ((await link.getAttribute('aria-label')) ?? '').trim()
		const href = await link.getAttribute('href')
		expect(href).toBeTruthy()

		await page.goto(href ?? '')
		await expect(
			page.getByRole('heading', { name: title, exact: true })
		).toBeVisible()
		// The version is pinned by the registry stub's echo.
		await expect(page.getByText('1.0.0')).toBeVisible()
		await expect(page.getByText('Registry name')).toBeVisible()
	})

	test('adds from the detail page and lands on the installed server', async ({
		page
	}) => {
		// The stub's install template points at a local MCP fixture.
		const mcp = await startMcpFixture('127.0.0.1', 3520)
		let installedId: string | undefined
		try {
			await page.goto('/plugins/catalog')
			await page.getByRole('link', { name: 'GitHub', exact: true }).click()

			await page.getByRole('button', { name: 'Add plugin' }).click()
			await expect(page.getByLabel('Name')).toHaveValue('GitHub')
			await expect(page.getByLabel('URL')).toHaveValue(
				'http://127.0.0.1:3520/mcp'
			)

			await page
				.getByLabel(/Headers — KEY: VALUE per line/)
				.fill('Authorization: token')
			// The stub's remote is a loopback cleartext destination: both
			// approvals must be re-ticked.
			await page
				.getByRole('checkbox', { name: /Allow non-public destinations/ })
				.click()
			await page
				.getByRole('checkbox', {
					name: /Allow credentials over insecure HTTP/
				})
				.click()
			const created = page.waitForResponse(
				(response) =>
					response.request().method() === 'POST' &&
					new URL(response.url()).pathname === '/api/mcp/servers'
			)
			await page.getByRole('button', { name: 'Add server' }).click()
			const response = await created
			expect(response.ok()).toBe(true)
			const saved = (await response.json()) as McpServerWithToolsResponse
			installedId = saved.server.id

			// The new server's own page: snapshot facts, Remove, real tools.
			await expect(page).toHaveURL(
				(url) => url.pathname === `/plugins/installed/mcp/${installedId}`
			)
			await expect(page.getByText('Catalog version')).toBeVisible()
			await expect(page.getByRole('button', { name: 'Remove' })).toBeVisible()
			await expect(
				page.getByRole('heading', { name: /^Tools\s*\(/ })
			).toBeVisible()

			// Shared backend: remove the installed server afterwards.
			await page.getByRole('button', { name: 'Remove' }).click()
			const dialog = page.getByRole('alertdialog')
			await dialog.getByRole('button', { name: 'Delete server' }).click()
			await expect(page).toHaveURL(/\/plugins\/catalog$/)
			installedId = undefined
		} finally {
			if (installedId) {
				await page.request
					.delete(`/api/mcp/servers/${installedId}`)
					.catch(() => undefined)
			}
			await mcp.close()
		}
	})
})
