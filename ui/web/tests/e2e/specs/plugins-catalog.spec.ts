import { type McpFixture, startMcpFixture } from '../fixtures/mcp-server'
import { expect, test } from '../setup/fixtures'

/**
 * The Plugins catalog: the index renders the embedded Featured snapshot
 * (offline-safe in real-backend runs), pages and searches without
 * touching the Installed sidebar, keeps entries non-interactive except
 * their +, and hands + to the existing MCP setup dialog.
 *
 * Registry browsing, detail and install lookups resolve upstream, so
 * they run in mock mode or — for real-backend runs — against the local
 * registry stub behind AVA_MCP_REGISTRY_URL (see ui/web/AGENTS.md,
 * "Real-backend e2e"). A real run without either fails outright with
 * instructions: the live registry's publisher-controlled content would
 * drift through assertions, and a quiet skip would hide the untested
 * surface.
 */
const useMocks = process.env.VITE_USE_MOCKS === 'true'
const registryStubbed = Boolean(process.env.AVA_MCP_REGISTRY_URL)

/** Fail, never skip: an untested registry surface must go red. */
function requireRegistryStub(): void {
	if (!useMocks && !registryStubbed) {
		throw new Error(
			'real-backend run needs the local registry stub: start it and set AVA_MCP_REGISTRY_URL (see ui/web/AGENTS.md, "Real-backend e2e"), or run with VITE_USE_MOCKS=true'
		)
	}
}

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
		// Page two's count pins the whole snapshot: the embedded
		// curated 26 (6 here) in real runs, 45 seeds (20) in mocks.
		await expect(entries).toHaveCount(useMocks ? 20 : 6)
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
		requireRegistryStub()

		await page.goto('/plugins/catalog')
		const entries = page.locator('[data-catalog-entry]')
		await expect(entries).toHaveCount(20)

		// The first row's + prefills the shared setup dialog from the
		// entry's install template: the mock's Featured 1, the curated
		// GitHub entry against the stub. A Featured row may also offer
		// Connect, so the Add action is named.
		await entries.first().getByRole('button', { name: /^Add / }).click()
		await expect(page.getByLabel('Name')).toHaveValue(
			useMocks ? 'Featured 1' : 'GitHub'
		)
		await expect(page.getByLabel('URL')).toHaveValue(
			useMocks ? 'https://featured.example/mcp' : 'http://127.0.0.1:3520/mcp'
		)

		await page.getByRole('button', { name: 'Cancel' }).click()
		await expect(page.getByLabel('Name')).toBeHidden()
		await expect(entries).toHaveCount(20)
		await expect(page.getByText('Page 1')).toBeVisible()
	})

	test('switches to the registry listing', async ({ page }) => {
		requireRegistryStub()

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

// Detail lookups resolve upstream: mock mode reads the seeded handlers,
// a real-backend run the registry stub behind AVA_MCP_REGISTRY_URL —
// and its absence fails every test below rather than skipping.
test.describe('catalog plugin detail', () => {
	test.beforeEach(() => requireRegistryStub())

	test('links from a row and restores browsing on Back', async ({ page }) => {
		await page.goto('/plugins/catalog')
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(20)
		await page.getByRole('button', { name: 'Next' }).click()
		await expect(page.getByText('Page 2')).toBeVisible()

		// Whichever row page two starts with — the mock's Featured 21,
		// the curated Linear in real runs — its link owns the detail.
		// Mocks serve the row's own title; the stub echoes the canonical
		// name as the detail's title, so the heading matches the row
		// only where the title is the fixture's fact.
		const link = page.locator('[data-catalog-entry]').first().getByRole('link')
		const title = ((await link.getAttribute('aria-label')) ?? '').trim()
		await link.click()

		// The detail page is its own route: identity, information, and no
		// Tools section (nothing is installed from here).
		if (useMocks) {
			await expect(
				page.getByRole('heading', { name: title, exact: true })
			).toBeVisible()
		} else {
			await expect(page).toHaveURL(/\/plugins\/catalog\/[A-Za-z0-9_-]+/)
		}
		await expect(page.getByText('Catalog version')).toBeVisible()
		await expect(page.getByRole('heading', { name: /^Tools/ })).toHaveCount(0)
		await expect(page.getByRole('switch')).toHaveCount(0)

		await page.goBack()
		await expect(page.getByText('Page 2')).toBeVisible()
		await expect(page.locator('[data-catalog-entry]')).toHaveCount(
			useMocks ? 20 : 6
		)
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
		// The version is pinned fixture data in both modes: the mock's
		// default and the stub's echo agree.
		await expect(page.getByText('1.0.0')).toBeVisible()
		await expect(page.getByText('Registry name')).toBeVisible()
	})

	test('adds from the detail page and lands on the installed server', async ({
		page
	}) => {
		// A real install connects to the template's remote — the stub
		// points it at a local MCP fixture, running before the create.
		let mcp: McpFixture | undefined
		if (!useMocks) {
			mcp = await startMcpFixture('127.0.0.1', 3520)
		}
		try {
			await page.goto('/plugins/catalog')
			await page
				.getByRole('link', {
					name: useMocks ? 'Featured 1' : 'GitHub',
					exact: true
				})
				.click()

			await page.getByRole('button', { name: 'Add plugin' }).click()
			await expect(page.getByLabel('Name')).toHaveValue(
				useMocks ? 'Featured 1' : 'GitHub'
			)
			await expect(page.getByLabel('URL')).toHaveValue(
				useMocks ? 'https://featured.example/mcp' : 'http://127.0.0.1:3520/mcp'
			)

			await page
				.getByLabel(/Headers — KEY: VALUE per line/)
				.fill('Authorization: token')
			if (!useMocks) {
				// The stub's remote is a loopback cleartext destination:
				// both approvals must be re-ticked.
				await page
					.getByRole('checkbox', { name: /Allow non-public destinations/ })
					.click()
				await page
					.getByRole('checkbox', {
						name: /Allow credentials over insecure HTTP/
					})
					.click()
			}
			await page.getByRole('button', { name: 'Add server' }).click()

			// The new server's own page: snapshot facts, Remove, real tools.
			await expect(page).toHaveURL(/\/plugins\/installed\/mcp\//)
			await expect(page.getByText('Catalog version')).toBeVisible()
			await expect(page.getByRole('button', { name: 'Remove' })).toBeVisible()
			await expect(
				page.getByRole('heading', { name: /^Tools\s*\(/ })
			).toBeVisible()

			// Real runs share one long-lived service: leave nothing behind.
			if (!useMocks) {
				await page.getByRole('button', { name: 'Remove' }).click()
				const dialog = page.getByRole('alertdialog')
				await dialog.getByRole('button', { name: 'Delete server' }).click()
				await expect(page).toHaveURL(/\/plugins\/catalog$/)
			}
		} finally {
			await mcp?.close()
		}
	})
})
