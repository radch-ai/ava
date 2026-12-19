// tests/e2e/specs/mcp-servers.spec.ts
import type { Locator, Page } from '@playwright/test'
import { type McpFixture, startMcpFixture } from '../fixtures/mcp-server'
import { createAgentViaUi, openToolsPanel } from '../fixtures/ui'
import { expect, test } from '../setup/fixtures'

/**
 * The MCP server lifecycle on the Plugins section: a create that
 * cannot connect writes nothing, a healthy create lands its tools
 * globally on, the switches decide availability, a refresh never
 * disturbs a healthy server, and deleting the server cascades it out of
 * every panel.
 *
 * Serial: the tests read and mutate the one shared catalog.
 */
test.describe.configure({ mode: 'serial' })

const SERVER_NAME = 'Live Helper'

/** Mock mode drives the mock's URL sentinels; a real-backend run starts
 * its own MCP fixture on an ephemeral port (AVA_E2E_MCP_URL points the
 * suite at an external server instead). */
const useMocks = process.env.VITE_USE_MOCKS === 'true'
const externalFixtureUrl = process.env.AVA_E2E_MCP_URL
let fixtureUrl = 'http://127.0.0.1:3333'
let fixture: McpFixture | undefined
// Serial state: the gated-agent test mints a second agent whose panel
// the blocker and cascade tests read.
let toolTwoAgentId = ''

test.beforeAll(async ({ request }) => {
	if (!useMocks) {
		// The suite is serial over the shared catalog: clear any Live
		// Helper or Skip Helper an aborted earlier run left behind, so
		// the create tests start from absence.
		await request.post('/api/auth/exchange', {
			data: { token: process.env.AVA_UI_TOKEN }
		})
		const servers = (await (await request.get('/api/plugins/installed')).json())
			.servers as { id: string; name: string }[]
		await Promise.all(
			servers
				.filter((server) => [SERVER_NAME, 'Skip Helper'].includes(server.name))
				.map((server) => request.delete(`/api/mcp/servers/${server.id}`))
		)
	}
	if (externalFixtureUrl) {
		fixtureUrl = externalFixtureUrl
		return
	}
	fixture = await startMcpFixture()
	fixtureUrl = fixture.url
})

test.afterAll(async () => {
	await fixture?.close()
})

/** The installed row in the plugins sidebar: the link that names it. */
function sidebarLink(page: Page, name: string): Locator {
	return page.getByRole('link', { name })
}

/** Open the server's detail page from the sidebar row. */
async function openServerDetail(page: Page, name = SERVER_NAME): Promise<void> {
	await page.goto('/plugins/catalog')
	await sidebarLink(page, name).click()
	await expect(page).toHaveURL(/\/plugins\/installed\/mcp\//)
	await expect(page.getByRole('heading', { name, exact: true })).toBeVisible()
}

/** Flip the server's global switch on its detail page and wait for its save. */
async function setServerEnabled(page: Page, enabled: boolean): Promise<void> {
	await openServerDetail(page)
	const sw = page.getByRole('switch', {
		name: `Enable ${SERVER_NAME} globally`
	})
	await expect(sw).toBeVisible()
	if ((await sw.getAttribute('aria-checked')) !== String(enabled)) {
		const saved = page.waitForResponse(
			(r) =>
				r.request().method() === 'PATCH' &&
				r.url().includes('/api/mcp/servers/')
		)
		await sw.click()
		await saved
	}
	await expect(sw).toHaveAttribute('aria-checked', String(enabled))
}

/** Flip the echo tool's global switch on the server's detail page and wait. */
async function setEchoEnabled(page: Page, enabled: boolean): Promise<void> {
	await openServerDetail(page)
	const sw = page.getByRole('switch', { name: 'Enable echo globally' })
	await expect(sw).toBeVisible()
	if ((await sw.getAttribute('aria-checked')) !== String(enabled)) {
		const saved = page.waitForResponse(
			(r) => r.request().method() === 'PATCH' && r.url().includes('/api/tools/')
		)
		await sw.click()
		await saved
	}
	await expect(sw).toHaveAttribute('aria-checked', String(enabled))
}

test('the http create form opens on the endpoint field', async ({ page }) => {
	await page.goto('/plugins/catalog')
	await page.getByRole('button', { name: 'Add MCP server' }).click()

	await expect(page.getByLabel('URL')).toBeVisible()
})

test('a create that cannot connect writes nothing', async ({ page }) => {
	await page.goto('/plugins/catalog')
	await page.getByRole('button', { name: 'Add MCP server' }).click()

	await page.getByLabel('Name').fill(SERVER_NAME)
	await page.getByLabel('URL').fill('not-a-url')
	await page.getByRole('button', { name: 'Add server' }).click()

	await expect(page.getByText(/http\(s\) url/i)).toBeVisible()
	await expect(sidebarLink(page, SERVER_NAME)).toHaveCount(0)
})

test('a healthy create lands a sidebar row with its tools enabled', async ({
	page
}) => {
	await page.goto('/plugins/catalog')
	await page.getByRole('button', { name: 'Add MCP server' }).click()

	await page.getByLabel('Name').fill(SERVER_NAME)
	await page.getByLabel('URL').fill(`${fixtureUrl}/mcp`)
	await page
		.getByLabel('Headers — KEY: VALUE per line')
		.fill('Authorization: Bearer canary-value')
	await page
		.getByRole('checkbox', { name: /Allow non-public destinations/ })
		.click()
	await page
		.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
		.click()
	await expect(page.locator('p', { hasText: 'cleartext' })).toBeVisible()
	await page.getByRole('button', { name: 'Add server' }).click()

	// The row joins the sidebar's installed list; its tools live on the
	// detail page.
	await expect(sidebarLink(page, SERVER_NAME)).toBeVisible()
	// Sealed values never render — key names only.
	await expect(page.getByText('canary-value')).toHaveCount(0)

	await openServerDetail(page)
	await expect(
		page.getByRole('heading', { name: /^Tools \(\d+\)$/ })
	).toBeVisible()
	// Every newly discovered tool is enabled without another approval.
	await expect(
		page.getByRole('switch', { name: 'Enable echo globally' })
	).toHaveAttribute('aria-checked', 'true')
})

// Runs after the create: in real mode the suite's own server is the
// only installed row; mock mode also carries the seeded Notes MCP.
test('the installed page states the inheritance rule', async ({ page }) => {
	await page.goto('/plugins/catalog')
	await page.getByRole('link', { name: SERVER_NAME }).click()
	await expect(page).toHaveURL(/\/plugins\/installed\/mcp\//)
	await expect(
		page.getByText(/available to every agent using that server/)
	).toBeVisible()
})

test('the server switch persists its off state', async ({ page }) => {
	await openServerDetail(page)
	const gate = page.getByRole('switch', {
		name: `Enable ${SERVER_NAME} globally`
	})
	await expect(gate).toHaveAttribute('aria-checked', 'true')

	// The toggle queue debounces its PATCH: wait for the save before
	// the fresh load races it.
	const saved = page.waitForResponse(
		(r) =>
			r.request().method() === 'PATCH' && r.url().includes('/api/mcp/servers/')
	)
	await gate.click()
	await saved
	await expect(gate).toHaveAttribute('aria-checked', 'false')
	// The saved state survives a fresh load of the page.
	await openServerDetail(page)
	await expect(gate).toHaveAttribute('aria-checked', 'false')

	// Restore for the remaining tests.
	const restored = page.waitForResponse(
		(r) =>
			r.request().method() === 'PATCH' && r.url().includes('/api/mcp/servers/')
	)
	await gate.click()
	await restored
	await expect(gate).toHaveAttribute('aria-checked', 'true')
})

test('a rejected refresh pauses the catalog until a healthy one', async ({
	page
}) => {
	test.slow()
	// Rejected generation: mock mode re-aims the edit dialog at a URL
	// the refresh handler treats as security-invalid; the real run
	// flips its own fixture to the deep-schema listing.
	if (useMocks) {
		await openServerDetail(page)
		await page.getByRole('button', { name: `Edit ${SERVER_NAME}` }).click()
		await page.getByLabel('URL').fill(`${fixtureUrl}/paused`)
		// The destination change resets both approvals: re-approve the
		// loopback destination the sentinel lives on.
		await page
			.getByRole('checkbox', { name: /Allow non-public destinations/ })
			.click()
		await page
			.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
			.click()
		const saved = page.waitForResponse(
			(r) =>
				r.request().method() === 'PATCH' &&
				r.url().includes('/api/mcp/servers/')
		)
		await page.getByRole('button', { name: 'Save changes' }).click()
		await saved
	} else {
		await page.request.get(`${fixtureUrl}/__fixture/pause`)
	}

	// The refresh answers with the rejection and the page shows it —
	// the banner carries the rejection's own code, not the fallback.
	await openServerDetail(page)
	await page.getByRole('button', { name: `Refresh ${SERVER_NAME}` }).click()
	await expect(
		page.getByText(/Connection check failed:.*catalog_invalid_schema/)
	).toBeVisible()
	// The failed refresh re-ran the load: the page's own notice carries
	// the pause and the cause beside the banner.
	await expect(
		page.getByRole('alert').filter({ hasText: 'Paused.' })
	).toBeVisible()

	// The pause is durable where it renders: an agent's panel carries
	// the server as globally unavailable, linked to this page.
	const agentId = await createAgentViaUi(page, `Paused Probe ${Date.now()}`)
	await page.goto(`/agent/${agentId}`)
	const sheet = await openToolsPanel(page)
	const pausedLink = sheet.getByRole('link', {
		name: 'Unavailable globally — Manage in Plugins'
	})
	await expect(pausedLink).toBeVisible()
	await page.keyboard.press('Escape')
	await expect(sheet).not.toBeVisible({ timeout: 5000 })

	// The pause is durable on the server's own page: it states the pause
	// and the cause the backend recorded.
	await openServerDetail(page)
	await expect(
		page.getByRole('alert').filter({ hasText: 'Paused.' })
	).toBeVisible()

	// A healthy listing unpauses the same way: mock mode's second
	// refresh on the sentinel falls through to the healthy branch, the
	// real fixture restores its listing.
	if (!useMocks) {
		await page.request.get(`${fixtureUrl}/__fixture/ok`)
	}
	await openServerDetail(page)
	const recovered = page.waitForResponse(
		(r) => r.request().method() === 'POST' && r.url().includes('/refresh')
	)
	await page.getByRole('button', { name: `Refresh ${SERVER_NAME}` }).click()
	await recovered
	await expect(page.getByText(/catalog_invalid_schema/)).toHaveCount(0)

	// The paused blocker is gone from the agent's panel.
	await page.goto(`/agent/${agentId}`)
	const reopened = await openToolsPanel(page)
	await expect(
		reopened.getByRole('link', {
			name: 'Unavailable globally — Manage in Plugins'
		})
	).toHaveCount(0)
	await page.keyboard.press('Escape')
	await expect(reopened).not.toBeVisible({ timeout: 5000 })

	// Mock mode leaves the sentinel URL behind: restore the original.
	if (useMocks) {
		await openServerDetail(page)
		await page.getByRole('button', { name: `Edit ${SERVER_NAME}` }).click()
		await page.getByLabel('URL').fill(`${fixtureUrl}/mcp`)
		await page
			.getByRole('checkbox', { name: /Allow non-public destinations/ })
			.click()
		await page
			.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
			.click()
		const restored = page.waitForResponse(
			(r) =>
				r.request().method() === 'PATCH' &&
				r.url().includes('/api/mcp/servers/')
		)
		await page.getByRole('button', { name: 'Save changes' }).click()
		await restored
	}
})

test('refresh keeps a healthy server healthy', async ({ page }) => {
	await openServerDetail(page)
	const refreshed = page.waitForResponse(
		(r) => r.request().method() === 'POST' && r.url().includes('/refresh')
	)
	await page.getByRole('button', { name: `Refresh ${SERVER_NAME}` }).click()
	await refreshed
	// No error banner appears and the page stays.
	await expect(page.getByText(/Failed to refresh server/)).toHaveCount(0)
	await expect(
		page.getByRole('heading', { name: SERVER_NAME, exact: true })
	).toBeVisible()
})

test('a global enable reaches a gated agent except where it opted out', async ({
	page
}) => {
	test.slow()
	// The operator enables the tool globally; nothing is written per agent.
	await setEchoEnabled(page, true)
	const toolUser = await createAgentViaUi(page, `Tool User ${Date.now()}`)

	// The agent's gate inherits the tool.
	let sheet = await openToolsPanel(page)
	const gate = sheet.getByRole('switch', {
		name: `Enable ${SERVER_NAME} for this agent`
	})
	await expect(gate).toHaveAttribute('aria-checked', 'false')
	await gate.click()
	await expect(gate).toHaveAttribute('aria-checked', 'true')
	await sheet.getByRole('button', { name: SERVER_NAME }).click()
	const tool = sheet.getByRole('switch', {
		name: 'Enable echo for this agent'
	})
	await expect(tool).toHaveAttribute('aria-checked', 'true')

	// The agent opts out of the tool.
	const off = page.waitForResponse(
		(r) =>
			r.request().method() === 'PATCH' &&
			r.url().includes(`/api/agent/${toolUser}/tools/`)
	)
	await tool.click()
	await off
	await expect(tool).toHaveAttribute('aria-checked', 'false')

	// Gate off -> on preserves the opt-out: only the agent's own switch
	// changes it. Each flip waits for its save — the switch is inert
	// while a toggle is flushing.
	const gateSaved = () =>
		page.waitForResponse(
			(r) =>
				r.request().method() === 'PATCH' &&
				r.url().includes(`/api/agent/${toolUser}/mcp/`)
		)
	const gateOffSaved = gateSaved()
	await gate.click()
	await gateOffSaved
	await expect(gate).toHaveAttribute('aria-checked', 'false')
	const gateOnSaved = gateSaved()
	await gate.click()
	await gateOnSaved
	await expect(gate).toHaveAttribute('aria-checked', 'true')
	// Passing through gate-off collapses the section by design; the
	// opt-out is still in force behind the re-expanded section.
	await sheet.getByRole('button', { name: SERVER_NAME }).click()
	await expect(tool).toHaveAttribute('aria-checked', 'false')
	await page.keyboard.press('Escape')
	await expect(sheet).not.toBeVisible({ timeout: 5000 })

	// A second agent inherits the same globally enabled tool.
	const toolTwo = await createAgentViaUi(page, `Tool Two ${Date.now()}`)
	toolTwoAgentId = toolTwo
	sheet = await openToolsPanel(page)
	const secondGate = sheet.getByRole('switch', {
		name: `Enable ${SERVER_NAME} for this agent`
	})
	await secondGate.click()
	await expect(secondGate).toHaveAttribute('aria-checked', 'true')
	await sheet.getByRole('button', { name: SERVER_NAME }).click()
	await expect(
		sheet.getByRole('switch', { name: 'Enable echo for this agent' })
	).toHaveAttribute('aria-checked', 'true')
	await page.keyboard.press('Escape')
	await expect(sheet).not.toBeVisible({ timeout: 5000 })
})

test('a global blocker names itself and links to the page that owns it', async ({
	page
}) => {
	await setServerEnabled(page, false)

	await page.goto(`/agent/${toolTwoAgentId}`)
	const sheet = await openToolsPanel(page)
	const gate = sheet.getByRole('switch', {
		name: `Enable ${SERVER_NAME} for this agent`
	})
	await expect(gate).toBeDisabled()
	await expect(gate).toHaveAttribute('aria-checked', 'false')

	const link = sheet.getByRole('link', {
		name: 'Server disabled globally — Manage in Plugins'
	})
	await expect(link).toBeVisible()
	await link.click()
	await expect(page).toHaveURL(/\/plugins\/installed\/mcp\//)

	// Restore for the remaining tests.
	await setServerEnabled(page, true)
})

test('the detail page inspects a stored definition', async ({ page }) => {
	await openServerDetail(page)

	await page.getByRole('button', { name: 'Show echo definition' }).click()

	const dialog = page.getByRole('dialog')
	await expect(dialog).toBeVisible()
	// The pretty-printed stored definition — the response carries
	// nothing but the server-fed JSON.
	await expect(dialog.getByText('"type": "object"')).toBeVisible()
	// An unchanged definition never flags red.
	await expect(
		page.getByRole('button', { name: 'Show echo definition' })
	).not.toHaveClass(/text-destructive/)

	await page.keyboard.press('Escape')
	await expect(dialog).not.toBeVisible()
})

test('deleting the server cascades it out of the agent panel', async ({
	page
}) => {
	await openServerDetail(page)
	await page.getByRole('button', { name: 'Remove' }).click()
	const dialog = page.getByRole('alertdialog', {
		name: `Delete ${SERVER_NAME}?`
	})
	await expect(dialog).toBeVisible()
	await dialog.getByRole('button', { name: 'Delete server' }).click()
	// The page leaves for the catalog grid and the row is gone from the sidebar.
	await expect(page).toHaveURL(/\/plugins\/catalog$/)
	await expect(sidebarLink(page, SERVER_NAME)).toHaveCount(0)
	await expect(
		page.getByRole('switch', { name: 'Enable echo globally' })
	).toHaveCount(0)

	// The agent's panel lost the server row with its tools.
	await page.goto(`/agent/${toolTwoAgentId}`)
	const sheet = await openToolsPanel(page)
	await expect(
		sheet.getByRole('switch', {
			name: `Enable ${SERVER_NAME} for this agent`
		})
	).toHaveCount(0)
	await expect(
		sheet.getByRole('switch', { name: 'Enable echo for this agent' })
	).toHaveCount(0)
})

test('a bad tool is skipped and the rest install', async ({ page }) => {
	test.slow()
	// The real run flips its own fixture to a listing with one deep tool
	// beside two good ones; mock mode's "skipped" URL is the same case.
	if (!useMocks) {
		await page.request.get(`${fixtureUrl}/__fixture/skip`)
	}
	await page.goto('/plugins/catalog')
	await page.getByRole('button', { name: 'Add MCP server' }).click()
	await page.getByLabel('Name').fill('Skip Helper')
	await page.getByLabel('URL').fill(`${fixtureUrl}/skipped`)
	await page
		.getByRole('checkbox', { name: /Allow non-public destinations/ })
		.click()
	await page
		.getByRole('checkbox', { name: /Allow credentials over insecure HTTP/ })
		.click()
	await page.getByRole('button', { name: 'Add server' }).click()

	await expect(sidebarLink(page, 'Skip Helper')).toBeVisible()
	await openServerDetail(page, 'Skip Helper')
	await expect(
		page.getByRole('heading', { name: /^Skipped tools\s*\(1\)$/ })
	).toBeVisible()
	await expect(
		page.getByText('input schema nests deeper than 32 levels')
	).toBeVisible()
	// The two good tools installed; the skipped tool has no row, so it has
	// no switch. The mock's skipped server serves one good tool, not two.
	if (!useMocks) {
		await expect(
			page.getByRole('heading', { name: /^Tools\s*\(2\)$/ })
		).toBeVisible()
		await expect(
			page.getByRole('switch', { name: 'Enable echo globally' })
		).toHaveCount(0)
		await page.request.get(`${fixtureUrl}/__fixture/ok`)
	}

	await page.getByRole('button', { name: 'Remove' }).click()
	await page
		.getByRole('alertdialog', { name: 'Delete Skip Helper?' })
		.getByRole('button', { name: 'Delete server' })
		.click()
	await expect(page).toHaveURL(/\/plugins\/catalog$/)
	await expect(sidebarLink(page, 'Skip Helper')).toHaveCount(0)
})
