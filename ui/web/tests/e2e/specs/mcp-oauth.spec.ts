import type { Page } from '@playwright/test'
import {
	type OAuthFixture,
	startOAuthProvider
} from '../fixtures/oauth-provider'
import { expect, test } from '../setup/fixtures'

/**
 * The Connect UI end to end: a real backend, a real browser, a TLS
 * authorization server and a Bearer-protected MCP server sharing one
 * fixture process. Sign-in tests register only in real-backend mode and
 * fail instead of skipping (like the registry specs): ava must trust
 * the fixture certificate.
 *
 *   SSL_CERT_FILE=$PWD/ui/web/tests/e2e/fixtures/oauth-provider.crt
 *
 * No OAuth origin is configured: each attempt's callback follows the
 * page the test drives. The catalog/banner tests need no provider and
 * run in both modes.
 */
const useMocks = process.env.VITE_USE_MOCKS === 'true'
const namePrefix = 'OAuth Fixture'

let fixture: OAuthFixture

test.beforeAll(async () => {
	// The catalog checks run in mock mode too and need no provider.
	if (!useMocks) fixture = await startOAuthProvider()
})

test.afterAll(async () => {
	await fixture?.close()
})

// The fixture's certificate is self-signed; the browser is told to trust
// it for this spec only.
test.use({ ignoreHTTPSErrors: true })

test.beforeEach(() => {
	// The catalog cases run without a provider (mock mode included).
	if (!useMocks)
		fixture.setMode({ registration: true, staticClient: undefined })
})

async function cleanup(page: Page): Promise<void> {
	const res = await page.request.get('/api/plugins/installed')
	if (!res.ok()) return
	const { servers } = (await res.json()) as {
		servers: Array<{ id: string; name: string }>
	}
	for (const server of servers.filter((row) =>
		row.name.startsWith(namePrefix)
	)) {
		await page.request.delete(`/api/mcp/servers/${server.id}`)
	}
}

/** Install the fixture server by hand, with the static header and both approvals. */
async function installFixture(page: Page, name: string): Promise<string> {
	await cleanup(page)
	await page.goto('/plugins/catalog')
	await page.getByRole('button', { name: 'Add MCP server' }).click()
	await page.getByLabel('Name').fill(name)
	await page.getByLabel('URL').fill(fixture.mcpUrl)
	await page
		.getByLabel('Headers — KEY: VALUE per line')
		.fill('Authorization: Bearer static-canary')
	await page
		.getByRole('checkbox', { name: /Allow non-public destinations/ })
		.click()
	await page
		.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
		.click()
	await page.getByRole('button', { name: 'Add server' }).click()

	await page.getByRole('link', { name }).click()
	await expect(page).toHaveURL(/\/plugins\/installed\/mcp\//)
	return new URL(page.url()).pathname.split('/').pop() ?? ''
}

const signInTests = useMocks ? test.describe.skip : test.describe
const registryStubbed = Boolean(process.env.AVA_MCP_REGISTRY_URL)

/** Fail, never skip: an untested registry surface must go red. */
function requireRegistryStub(): void {
	if (!useMocks && !registryStubbed) {
		throw new Error(
			'real-backend run needs the local registry stub: start it and set AVA_MCP_REGISTRY_URL (see ui/web/AGENTS.md, "Real-backend e2e"), or run with VITE_USE_MOCKS=true'
		)
	}
}

signInTests('mcp oauth sign-in', () => {
	// The signed-in server outlives the flow (its fixture port does
	// not): remove it so the shared backend sees no orphan.
	test.afterEach(async ({ page }) => {
		await cleanup(page)
	})

	test('connects a manual HTTP server in the same tab', async ({ page }) => {
		const name = `${namePrefix} Allow`
		const id = await installFixture(page, name)

		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		await page.waitForURL(/\/authorize/)
		await expect(
			page.getByRole('heading', { name: 'Authorize this MCP client?' })
		).toBeVisible()
		await page.getByRole('link', { name: 'Allow' }).click()

		await page.waitForURL(/\/plugins\/installed\/mcp\//)
		await expect(page.getByRole('status')).toHaveText('Connected successfully')
		await expect(
			page.getByRole('button', { name: 'Sign in again' })
		).toBeVisible()
		await expect(
			page.getByRole('switch', { name: `Enable ${name} globally` })
		).toBeVisible()
		await expect(
			page.getByRole('switch', { name: 'Enable echo globally' })
		).toBeVisible()
		await expect(page.getByRole('link', { name })).toHaveAttribute(
			'href',
			`/plugins/installed/mcp/${id}`
		)

		// Same instance, OAuth mode, and the request carried the issued
		// token rather than the manually supplied canary.
		const res = await page.request.get(`/api/mcp/servers/${id}`)
		expect(res.ok()).toBe(true)
		const body = (await res.json()) as { server: { authMode: string } }
		expect(body.server.authMode).toBe('oauth')
		expect(fixture.lastAuthorization()).toMatch(/^Bearer at_[0-9a-f]+$/)
	})

	test('denied consent keeps the working credentials', async ({ page }) => {
		const name = `${namePrefix} Deny`
		await installFixture(page, name)
		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		await page.waitForURL(/\/authorize/)
		await page.getByRole('link', { name: 'Allow' }).click()
		await page.waitForURL(/oauth=connected/)

		await page.getByRole('button', { name: 'Sign in again' }).click()
		await page.waitForURL(/\/authorize/)
		await page.getByRole('link', { name: 'Deny' }).click()
		await page.waitForURL(/oauth_error=denied/)

		await expect(page.getByRole('alert')).toHaveText(
			`Connecting ${name} failed: Sign-in was declined.`
		)
		// The existing grant still serves the connection.
		await page.getByRole('button', { name: `Refresh ${name}` }).click()
		await expect(
			page.getByRole('switch', { name: 'Enable echo globally' })
		).toBeVisible()
	})

	test('advanced setup appears only when the provider cannot register', async ({
		page
	}) => {
		fixture.setMode({
			registration: false,
			staticClient: { id: 'e2e-app', secret: 'e2e-secret' }
		})
		const name = `${namePrefix} Setup`
		await installFixture(page, name)

		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		await expect(
			page.getByRole('heading', { name: 'Finish sign-in setup' })
		).toBeVisible()
		await expect(
			page.getByText(`${new URL(page.url()).origin}/api/mcp/oauth/callback`)
		).toBeVisible()
		await page.getByLabel('Client ID').fill('e2e-app')
		await page.getByLabel('Client secret (optional)').fill('wrong-secret')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()

		await page.waitForURL(/\/authorize/)
		await page.getByRole('link', { name: 'Allow' }).click()
		await page.waitForURL(/oauth_error=exchange_failed/)
		await expect(page.getByRole('alert')).toHaveText(
			`Connecting ${name} failed: The sign-in could not be completed with the provider.`
		)

		// The correct secret completes the same flow.
		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		await page.getByLabel('Client ID').fill('e2e-app')
		await page.getByLabel('Client secret (optional)').fill('e2e-secret')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()
		await page.waitForURL(/\/authorize/)
		await page.getByRole('link', { name: 'Allow' }).click()
		await page.waitForURL(/oauth=connected/)
		await expect(page.getByRole('status')).toHaveText('Connected successfully')

		// The saved client setup is reused: a second sign-in goes
		// straight to the provider without the setup dialog.
		await page.getByRole('button', { name: 'Sign in again' }).click()
		await page.waitForURL(/\/authorize/)
		await expect(
			page.getByRole('heading', { name: 'Finish sign-in setup' })
		).toHaveCount(0)
		await page.getByRole('link', { name: 'Allow' }).click()
		await page.waitForURL(/oauth=connected/)
		await expect(page.getByRole('status')).toHaveText('Connected successfully')
	})
})

// The same flow opened through another loopback name uses that page's
// own callback; no configured origin decides where the provider returns.
signInTests('mcp oauth sign-in from localhost', () => {
	test.use({ baseURL: 'http://localhost:4173' })

	test.afterEach(async ({ page }) => {
		await cleanup(page)
	})

	test("uses the page's own callback", async ({ page }) => {
		fixture.setMode({
			registration: false,
			staticClient: { id: 'e2e-app', secret: 'e2e-secret' }
		})
		const name = `${namePrefix} Localhost`
		await installFixture(page, name)
		await page.getByRole('button', { name: 'Connect OAuth' }).click()
		await expect(
			page.getByText('http://localhost:4173/api/mcp/oauth/callback')
		).toBeVisible()
		await page.getByLabel('Client ID').fill('e2e-app')
		await page.getByLabel('Client secret (optional)').fill('e2e-secret')
		await page.getByRole('button', { name: 'Continue to sign-in' }).click()
		await page.waitForURL(/\/authorize/)
		await page.getByRole('link', { name: 'Allow' }).click()
		// The return stays on the hostname the flow started at.
		await expect(page).toHaveURL(
			/^http:\/\/localhost:4173\/plugins\/installed\/mcp\/[^?]+\?oauth=connected/
		)
		await expect(page.getByRole('status')).toHaveText('Connected successfully')
	})
})

test.describe('catalog oauth surfaces', () => {
	test('the root redirects and featured cards offer Connect', async ({
		page
	}) => {
		requireRegistryStub()
		await page.goto('/plugins')
		await expect(page).toHaveURL(/\/plugins\/catalog$/)
		await expect(
			page.getByRole('heading', { name: 'Featured', exact: true })
		).toBeVisible()
		await expect(
			page.getByRole('button', { name: /^Connect / }).first()
		).toBeVisible()

		// The detail header uses the same action component.
		const row = page
			.locator('[data-catalog-entry]')
			.filter({ has: page.getByRole('button', { name: /^Connect / }) })
			.first()
		await row.getByRole('link').first().click()
		await expect(page).toHaveURL(/\/plugins\/catalog\/[A-Za-z0-9_-]+$/)
		await expect(page.getByRole('button', { name: 'Connect' })).toBeVisible()

		// Registry cards carry no capability: Add only.
		await page.goto('/plugins/catalog')
		await page.getByRole('button', { name: 'MCP Registry' }).click()
		await expect(page.locator('[data-catalog-entry]').first()).toBeVisible()
		await expect(page.getByRole('button', { name: /^Connect / })).toHaveCount(0)
	})

	test('callback failures render the named banner', async ({ page }) => {
		await page.goto('/plugins/catalog?oauth_error=denied&oauth_name=GitHub')
		await expect(page.getByRole('alert')).toHaveText(
			'Connecting GitHub failed: Sign-in was declined.'
		)

		// Browsing to an entry drops the return banner with the URL.
		await page
			.locator('[data-catalog-entry]')
			.first()
			.getByRole('link')
			.first()
			.click()
		await expect(page.getByRole('alert')).toHaveCount(0)

		// A detail return shows the same banner above its header.
		const detail = new URL(page.url())
		await page.goto(`${detail.pathname}?oauth_error=expired&oauth_name=GitHub`)
		await expect(page.getByRole('alert')).toHaveText(
			'Connecting GitHub failed: The sign-in attempt expired. Try again.'
		)
	})
})
