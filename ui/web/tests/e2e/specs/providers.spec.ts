// tests/e2e/specs/providers.spec.ts
import type {
	APIRequestContext,
	Locator,
	Page,
	Response
} from '@playwright/test'
import type {
	CreateProviderResponse,
	GetProvidersResponse,
	Provider
} from '#lib/types/provider'
import { exchangeUiToken, expect, test } from '../setup/fixtures'

/**
 * The Add/Edit provider form on /settings/providers against the real
 * backend: a create that cannot connect writes nothing, creates for
 * both protocols land rows with the normalized base URL and key
 * badge, a rename edit keeps the stored key, an edit that cannot
 * connect leaves saved state unchanged, and delete takes a second
 * click.
 *
 * Serial over the one shared backend: the edit and delete tests reuse
 * the rows the create tests make, so the creates are the only live
 * prompt probes.
 */
test.describe.configure({ mode: 'serial' })

const UNREACHABLE_URL = 'http://127.0.0.1:1/v1'
const UNREACHABLE_ERROR =
	/Connection check failed: could not reach http:\/\/127\.0\.0\.1:1\/v1/
const RESERVED_NAMES = [
	'E2E Unreachable',
	'E2E OpenAI',
	'E2E OpenAI Renamed',
	'E2E Anthropic'
]
const KEYLESS = 'xxx'
const DEV_VARS = [
	'AVA_DEV_OPENAI_BASE_URL',
	'AVA_DEV_OPENAI_API_KEY',
	'AVA_DEV_ANTHROPIC_BASE_URL',
	'AVA_DEV_ANTHROPIC_API_KEY'
]

type DevEnv = {
	openaiBaseUrl: string
	openaiKey: string
	anthropicBaseUrl: string
	anthropicKey: string
}
type StoredProvider = Pick<
	Provider,
	'id' | 'name' | 'baseUrl' | 'protocol' | 'hasKey'
>
type Method = 'POST' | 'PATCH' | 'DELETE'

let dev: DevEnv
const createdIds = new Set<string>()
let openaiId = ''
let anthropicId = ''
let expectedOpenAIUrl = ''
let expectedAnthropicUrl = ''

function readDevEnv(): DevEnv {
	const missing = DEV_VARS.filter((name) => !process.env[name]?.trim())
	if (missing.length > 0) {
		throw new Error(
			`providers.spec requires ${missing.join(', ')}: set them in .env (see .env.example) and run \`just test-ui-e2e\``
		)
	}
	const value = (name: string): string => (process.env[name] ?? '').trim()
	const key = (name: string): string =>
		value(name) === KEYLESS ? '' : value(name)
	return {
		openaiBaseUrl: value('AVA_DEV_OPENAI_BASE_URL'),
		openaiKey: key('AVA_DEV_OPENAI_API_KEY'),
		anthropicBaseUrl: value('AVA_DEV_ANTHROPIC_BASE_URL'),
		anthropicKey: key('AVA_DEV_ANTHROPIC_API_KEY')
	}
}

async function listProviders(request: APIRequestContext): Promise<Provider[]> {
	const res = await request.get('/api/providers')
	expect(res.ok(), `GET /api/providers: ${res.status()}`).toBe(true)
	return ((await res.json()) as GetProvidersResponse).providers
}

function findProvider(providers: Provider[], name: string): Provider {
	const found = providers.find((p) => p.name === name)
	if (!found)
		throw new Error(
			`the stack booted without ${name}: see .env.example and \`just test-ui-e2e\``
		)
	return found
}

function ownedRows(providers: Provider[]): Provider[] {
	return providers.filter(
		(p) => createdIds.has(p.id) || RESERVED_NAMES.includes(p.name)
	)
}

async function deleteOwned(request: APIRequestContext): Promise<void> {
	for (const p of ownedRows(await listProviders(request))) {
		const res = await request.delete(`/api/providers/${p.id}`)
		expect(
			res.ok(),
			`DELETE /api/providers/${p.id} (${p.name}): ${res.status()}`
		).toBe(true)
	}
	expect(
		ownedRows(await listProviders(request)),
		'rows owned by providers.spec survived cleanup'
	).toEqual([])
}

function row(page: Page, name: string): Locator {
	return page
		.locator('section > div')
		.filter({ has: page.getByRole('heading', { name, exact: true }) })
}

async function openAddForm(page: Page): Promise<void> {
	await page.goto('/settings/providers')
	await page.getByRole('button', { name: 'Add provider' }).click()
}

async function clickSending(
	page: Page,
	button: string,
	method: Method,
	path = '/api/providers',
	timeout = 20_000
): Promise<Response> {
	const sent = page.waitForResponse(
		(r) => r.request().method() === method && r.url().endsWith(path),
		{ timeout }
	)
	await page.getByRole('button', { name: button, exact: true }).click()
	return sent
}

async function expectFormClosed(page: Page): Promise<void> {
	await expect(page.getByLabel('Name', { exact: true })).toBeHidden({
		timeout: 15_000
	})
}

async function expectRow(
	page: Page,
	name: string,
	baseUrl: string,
	keyed: boolean
): Promise<void> {
	await expect(page.getByRole('heading', { name, exact: true })).toBeVisible()
	await expect(
		row(page, name).getByText(baseUrl, { exact: true })
	).toBeVisible()
	await expect(
		row(page, name).getByText(keyed ? 'Key set' : 'No key', {
			exact: true
		})
	).toBeVisible()
}

async function expectStoredProvider(
	request: APIRequestContext,
	expected: StoredProvider
): Promise<void> {
	const stored = (await listProviders(request)).find(
		(p) => p.id === expected.id
	)
	expect(
		stored,
		`provider ${expected.name} (${expected.id}) is listed`
	).toBeDefined()
	expect(stored).toMatchObject(expected)
}

test.beforeAll(async ({ request, baseURL }) => {
	dev = readDevEnv()
	await exchangeUiToken(request, baseURL)
	const providers = await listProviders(request)
	expectedOpenAIUrl = findProvider(providers, 'Dev (OpenAI)').baseUrl
	expectedAnthropicUrl = findProvider(providers, 'Dev (Anthropic)').baseUrl
	await deleteOwned(request)
})

test.afterAll(async ({ request, baseURL }) => {
	await exchangeUiToken(request, baseURL)
	await deleteOwned(request)
})

// A failed create leaves the typed key in the form, and Playwright copies
// the open page into error-context.md: blank it before the context closes.
test.afterEach(async ({ page }) => {
	if (!page.isClosed())
		await page.locator('input[type="password"]').evaluateAll((inputs) => {
			for (const input of inputs) (input as HTMLInputElement).value = ''
		})
})

test('a create that cannot connect writes nothing', async ({ page }) => {
	await openAddForm(page)
	await page.getByLabel('Name', { exact: true }).fill('E2E Unreachable')
	await page.getByLabel('Base URL').fill(UNREACHABLE_URL)
	expect((await clickSending(page, 'Save', 'POST')).status()).toBe(400)
	await expect(page.getByLabel('Name', { exact: true })).toHaveValue(
		'E2E Unreachable'
	)
	await expect(page.getByLabel('Base URL')).toHaveValue(UNREACHABLE_URL)
	await expect(page.getByText(UNREACHABLE_ERROR)).toBeVisible()
	await page.getByRole('button', { name: 'Cancel', exact: true }).click()
	await expectFormClosed(page)
	await expect(row(page, 'E2E Unreachable')).toHaveCount(0)
	expect((await listProviders(page.request)).map((p) => p.name)).not.toContain(
		'E2E Unreachable'
	)
})

test('an OpenAI Responses create lands a row with the saved connection', async ({
	page
}) => {
	await openAddForm(page)
	await expect(page.getByLabel('Protocol')).toHaveText('OpenAI Responses')
	await page.getByLabel('Name', { exact: true }).fill('E2E OpenAI')
	await page.getByLabel('Base URL').fill(dev.openaiBaseUrl)
	if (dev.openaiKey !== '') await page.getByLabel('API key').fill(dev.openaiKey)
	const res = await clickSending(page, 'Save', 'POST')
	expect(res.status()).toBe(201)
	openaiId = ((await res.json()) as CreateProviderResponse).id
	createdIds.add(openaiId)
	await expectFormClosed(page)
	await expectRow(page, 'E2E OpenAI', expectedOpenAIUrl, dev.openaiKey !== '')
	await expectStoredProvider(page.request, {
		id: openaiId,
		name: 'E2E OpenAI',
		baseUrl: expectedOpenAIUrl,
		protocol: 'openai-responses',
		hasKey: dev.openaiKey !== ''
	})
})

test('an Anthropic-compatible create lands a row with the saved connection', async ({
	page
}) => {
	await openAddForm(page)
	await page.getByLabel('Protocol').click()
	await page
		.getByRole('option', { name: 'Anthropic-compatible (Messages)' })
		.click()
	await expect(page.getByLabel('Protocol')).toHaveText(
		'Anthropic-compatible (Messages)'
	)
	await page.getByLabel('Name', { exact: true }).fill('E2E Anthropic')
	await page.getByLabel('Base URL').fill(dev.anthropicBaseUrl)
	if (dev.anthropicKey !== '')
		await page.getByLabel('API key').fill(dev.anthropicKey)
	const res = await clickSending(page, 'Save', 'POST')
	expect(res.status()).toBe(201)
	anthropicId = ((await res.json()) as CreateProviderResponse).id
	createdIds.add(anthropicId)
	await expectFormClosed(page)
	await expectRow(
		page,
		'E2E Anthropic',
		expectedAnthropicUrl,
		dev.anthropicKey !== ''
	)
	await expectStoredProvider(page.request, {
		id: anthropicId,
		name: 'E2E Anthropic',
		baseUrl: expectedAnthropicUrl,
		protocol: 'anthropic',
		hasKey: dev.anthropicKey !== ''
	})
})

test('a rename edit keeps the stored key and survives a reload', async ({
	page
}) => {
	await page.goto('/settings/providers')
	await row(page, 'E2E OpenAI').getByRole('button', { name: 'Edit' }).click()
	await expect(
		page.getByRole('heading', { name: 'Endpoint models' })
	).toBeVisible({ timeout: 10_000 })
	await expect(page.locator('form ul li').first()).toBeVisible()
	await page.getByLabel('Name', { exact: true }).fill('E2E OpenAI Renamed')
	expect(
		(
			await clickSending(page, 'Save', 'PATCH', `/api/providers/${openaiId}`)
		).status()
	).toBe(200)
	await expectFormClosed(page)
	await expectRow(
		page,
		'E2E OpenAI Renamed',
		expectedOpenAIUrl,
		dev.openaiKey !== ''
	)
	await expect(row(page, 'E2E OpenAI')).toHaveCount(0)
	await page.reload()
	await expectRow(
		page,
		'E2E OpenAI Renamed',
		expectedOpenAIUrl,
		dev.openaiKey !== ''
	)
	await expectStoredProvider(page.request, {
		id: openaiId,
		name: 'E2E OpenAI Renamed',
		baseUrl: expectedOpenAIUrl,
		protocol: 'openai-responses',
		hasKey: dev.openaiKey !== ''
	})
})

test('an edit that cannot connect leaves the saved connection unchanged', async ({
	page
}) => {
	await page.goto('/settings/providers')
	await row(page, 'E2E OpenAI Renamed')
		.getByRole('button', { name: 'Edit' })
		.click()
	await page.getByLabel('Base URL').fill(UNREACHABLE_URL)
	expect(
		(
			await clickSending(page, 'Save', 'PATCH', `/api/providers/${openaiId}`)
		).status()
	).toBe(400)
	await expect(page.getByLabel('Base URL')).toHaveValue(UNREACHABLE_URL)
	await expect(page.getByText(UNREACHABLE_ERROR)).toBeVisible()
	await page.getByRole('button', { name: 'Cancel', exact: true }).click()
	await expectFormClosed(page)
	await expectRow(
		page,
		'E2E OpenAI Renamed',
		expectedOpenAIUrl,
		dev.openaiKey !== ''
	)
	await expectStoredProvider(page.request, {
		id: openaiId,
		name: 'E2E OpenAI Renamed',
		baseUrl: expectedOpenAIUrl,
		protocol: 'openai-responses',
		hasKey: dev.openaiKey !== ''
	})
})

test('delete removes the provider behind a second click', async ({ page }) => {
	await page.goto('/settings/providers')
	await row(page, 'E2E Anthropic').getByRole('button', { name: 'Edit' }).click()
	const arm = page.getByRole('button', { name: 'Delete', exact: true })
	await arm.click()
	await expect(
		page.getByRole('button', { name: 'Delete provider?' })
	).toBeVisible()
	await expect(arm).toHaveCount(0)
	// Deleting evicts the listing cache shared with Dev (Anthropic), so
	// the post-delete catalog refresh lists it live; let that refresh
	// finish before the page closes so the cache stays warm for
	// downstream specs and no in-flight request is aborted.
	const refreshed = page.waitForResponse(
		(r) =>
			r.request().method() === 'GET' &&
			r.url().endsWith('/api/models') &&
			r.ok()
	)
	expect(
		(
			await clickSending(
				page,
				'Delete provider?',
				'DELETE',
				`/api/providers/${anthropicId}`
			)
		).status()
	).toBe(200)
	await refreshed
	await expectFormClosed(page)
	await expect(row(page, 'E2E Anthropic')).toHaveCount(0)
	expect((await listProviders(page.request)).map((p) => p.id)).not.toContain(
		anthropicId
	)
})
