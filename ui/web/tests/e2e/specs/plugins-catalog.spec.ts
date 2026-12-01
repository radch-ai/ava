import { expect, test } from '../setup/fixtures'

/**
 * The Plugins catalog: the index renders the embedded Featured snapshot
 * (offline-safe in real-backend runs), pages and searches without
 * touching the Installed sidebar, keeps entries non-interactive except
 * their +, and hands + to the existing MCP setup dialog.
 *
 * Registry browsing and install-template lookups proxy live upstreams,
 * so those run only in mock mode where the deterministic handlers serve
 * them.
 */
const useMocks = process.env.VITE_USE_MOCKS === 'true'

test.describe('plugins catalog', () => {
	test('browses the featured snapshot with offline paging', async ({
		page
	}) => {
		await page.goto('/plugins')

		await expect(
			page.getByRole('heading', { name: 'Featured', exact: true })
		).toBeVisible()
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)
		await expect(page.getByText('Page 1')).toBeVisible()

		await page.getByRole('button', { name: 'Next' }).click()
		await expect(page.getByText('Page 2')).toBeVisible()
		// The pager's disabled-at-the-end rules are unit-covered; here the
		// back edge proves cursor history survived the forward step.
		await expect(page.getByRole('button', { name: 'Previous' })).toBeEnabled()

		await page.getByRole('button', { name: 'Previous' }).click()
		await expect(page.getByText('Page 1')).toBeVisible()
	})

	test('searches the catalog independently of installed', async ({ page }) => {
		await page.goto('/plugins')
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)

		// Real runs search the curated registry names; mock runs the
		// deterministic seeds. Either way one row survives.
		const search = page.getByLabel('Search catalog')
		await search.fill(useMocks ? 'featured-01' : 'context')
		await expect(entries).toHaveCount(1)

		await search.fill('')
		await expect(entries).toHaveCount(20)
	})

	test('links each entry to its detail page and keeps + independent', async ({
		page
	}) => {
		await page.goto('/plugins')
		const first = page.locator('[data-catalog-entry]').first()
		await expect(first).toBeVisible()

		// The identity block is a link; the trailing + is a sibling
		// control, so adding never navigates.
		await expect(first.getByRole('link')).toHaveCount(1)
		await expect(first.getByRole('button')).toHaveCount(1)
		await expect(first.getByRole('link')).toHaveAttribute(
			'href',
			/\/plugins\/catalog\/[A-Za-z0-9_-]+$/
		)
	})

	test('opens the prefilled setup dialog and keeps browsing on cancel', async ({
		page
	}) => {
		test.skip(
			!useMocks,
			'real-backend install lookups resolve through the live MCP Registry'
		)

		await page.goto('/plugins')
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)

		await page
			.getByRole('button', { name: 'Add Featured 1', exact: true })
			.click()
		await expect(page.getByLabel('Name')).toHaveValue('Featured 1')
		await expect(page.getByLabel('URL')).toHaveValue(
			'https://featured.example/mcp'
		)

		await page.getByRole('button', { name: 'Cancel' }).click()
		await expect(page.getByLabel('Name')).toBeHidden()
		await expect(entries).toHaveCount(20)
		await expect(page.getByText('Page 1')).toBeVisible()
	})

	test('switches to the registry listing', async ({ page }) => {
		test.skip(
			!useMocks,
			'registry browsing proxies the live MCP Registry in real-backend runs'
		)

		await page.goto('/plugins')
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

// Detail lookups resolve through the live MCP Registry in real-backend
// runs, so the detail surface is exercised in mock mode where the
// deterministic handlers serve both the entry and its snapshot.
test.describe('catalog plugin detail', () => {
	test.skip(
		!useMocks,
		'detail lookups proxy the live MCP Registry in real-backend runs'
	)

	test('links from a row and restores browsing on Back', async ({ page }) => {
		await page.goto('/plugins')
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(20)
		await page.getByRole('button', { name: 'Next' }).click()
		await expect(page.getByText('Page 2')).toBeVisible()

		await page.getByRole('link', { name: 'Featured 31', exact: true }).click()

		// The detail page is its own route: identity, information, and no
		// Tools section (nothing is installed from here).
		await expect(
			page.getByRole('heading', { name: 'Featured 31' })
		).toBeVisible()
		await expect(page.getByText('Catalog version')).toBeVisible()
		await expect(page.getByRole('heading', { name: /^Tools/ })).toHaveCount(0)
		await expect(page.getByRole('switch')).toHaveCount(0)

		await page.goBack()
		await expect(page.getByText('Page 2')).toBeVisible()
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(20)
	})

	test('loads a detail URL directly', async ({ page }) => {
		// Encode io.upstash/context7 exactly as the app does.
		await page.goto('/plugins')
		const href = await page
			.locator('[data-catalog-entry]')
			.getByRole('link', { name: 'Featured 5', exact: true })
			.getAttribute('href')
		expect(href).toBeTruthy()

		await page.goto(href ?? '')
		await expect(
			page.getByRole('heading', { name: 'Featured 5' })
		).toBeVisible()
		await expect(page.getByText('1.0.0')).toBeVisible()
		await expect(page.getByText('Registry name')).toBeVisible()
	})

	test('adds from the detail page and lands on the installed server', async ({
		page
	}) => {
		await page.goto('/plugins')
		await page.getByRole('link', { name: 'Featured 1', exact: true }).click()

		await page.getByRole('button', { name: 'Add plugin' }).click()
		await expect(page.getByLabel('Name')).toHaveValue('Featured 1')
		await expect(page.getByLabel('URL')).toHaveValue(
			'https://featured.example/mcp'
		)

		await page
			.getByLabel(/Headers — KEY: VALUE per line/)
			.fill('Authorization: token')
		await page.getByRole('button', { name: 'Add server' }).click()

		// The new server's own page: snapshot facts, Remove, real tools.
		await expect(page).toHaveURL(/\/plugins\/installed\/mcp\/featured-1$/)
		await expect(page.getByText('Catalog version')).toBeVisible()
		await expect(page.getByRole('button', { name: 'Remove' })).toBeVisible()
		await expect(
			page.getByRole('heading', { name: /^Tools\s*\(/ })
		).toBeVisible()
	})
})
