/**
 * The real Memory runtime acceptance journey — one ordered story over
 * one genuine installation, driven only through ordinary page controls
 * and real application requests. No MSW, no response fulfillment, no
 * injected state: every success and failure observed here is the
 * running app's answer.
 *
 * Stages: A cold 1.2.3 install through a draft Test; B Save/persist/
 * ownership incl. an ava restart; C read-only Check, deterministic
 * failed-launcher rollback, then the genuine 1.3.0 upgrade; D keyless
 * and protected External HTTP with vault audits, immediate stored-key
 * removal, credential-failure preservation, and Off. The run's
 * teardown contract is asserted by the dedicated cleanup regression
 * tests, not here.
 */

import type { Page, Response } from '@playwright/test'

import { control, expect, test } from './fixtures'
import type {
	AuditView,
	AvaChildrenView,
	ExternalStatusView,
	InstallationView,
	RestartAvaView,
	RollbackOutcomeView,
	StartExternalView,
	StopExternalView
} from './lib/control-types'
import {
	INITIAL_VERSION,
	OFFICIAL_RELEASE_URL,
	TARGET_VERSION
} from './lib/control-types'

// The protected fixture's tenant key reaches the journey only through the
// runner's private environment; it is typed into the page like any
// operator secret and never printed, titled, or interpolated.
const tenantKey = process.env.AVA_MEMORY_ACC_TENANT_KEY ?? ''

const leakedDevEnv = Object.keys(process.env)
	.filter((name) => name.startsWith('AVA_DEV_'))
	.sort()
if (leakedDevEnv.length > 0) {
	throw new Error(
		`dev credentials leaked to Playwright: ${leakedDevEnv.join(', ')}`
	)
}

function requiredEnv(name: string): string {
	const value = process.env[name]
	if (!value) {
		throw new Error(`${name} is missing — the runner must start the spec`)
	}
	return value
}

// The runner resolves one seeded provider row and model after ava starts;
// none of the dev URLs or credentials reach the browser process.
const providerName = requiredEnv('AVA_MEMORY_ACC_PROVIDER')
const providerId = requiredEnv('AVA_MEMORY_ACC_PROVIDER_ID')
const modelId = requiredEnv('AVA_MEMORY_ACC_MODEL')

interface SavedConfigView {
	mode: 'off' | 'external' | 'local'
	external: { baseUrl?: string; apiKeySet: boolean }
	local: {
		runtimePath?: string
		installIfMissing: boolean
		avaProvisioned: boolean
		model?: { id: string; providerId: string } | null
	}
}

const MEMORY_PATH = '/plugins/memory'
const INSTALL_TIMEOUT = 45 * 60_000
const SAVE_URL = /\/api\/memory($|\?)/

function apiUrl(page: Page, path: string): string {
	return new URL(path, page.url()).toString()
}

async function savedConfig(page: Page): Promise<SavedConfigView> {
	const response = await page.request.get(apiUrl(page, '/api/memory'))
	expect(response.status()).toBe(200)
	const body = (await response.json()) as { config: SavedConfigView }
	return body.config
}

async function rawMemoryBody(page: Page): Promise<string> {
	const response = await page.request.get(apiUrl(page, '/api/memory'))
	return await response.text()
}

async function openMemoryPage(page: Page): Promise<void> {
	await page.goto(MEMORY_PATH)
	await expect(
		page.getByRole('heading', { name: 'Memory', exact: true })
	).toBeVisible()
}

async function selectMode(
	page: Page,
	mode: 'off' | 'external' | 'local'
): Promise<void> {
	await page.locator(`input[name="memory-mode"][value="${mode}"]`).check()
}

/** Selects the runner-resolved model under its seeded provider. */
async function selectSeededModel(page: Page): Promise<void> {
	await page.locator('#memory-model button').first().click()
	const group = page.getByRole('group', {
		name: providerName,
		exact: true
	})
	await group.getByRole('option', { name: modelId, exact: true }).click()
	await expect(page.locator('#memory-model button')).toContainText(modelId)
}

async function clickAndAwait(
	page: Page,
	name: string | RegExp,
	urlPattern: string | RegExp
): Promise<Response> {
	const responsePromise = page.waitForResponse(urlPattern)
	await page.getByRole('button', { name }).click()
	return await responsePromise
}

function failureText(page: Page) {
	return page.locator('p.text-destructive').first()
}

function successText(page: Page) {
	return page.locator('p.text-emerald-700, p.text-emerald-400').first()
}

async function children(): Promise<AvaChildrenView> {
	return await control<AvaChildrenView>('avaChildren')
}

async function installation(): Promise<InstallationView> {
	return await control<InstallationView>('inspectInstallation')
}

/** PIDs of the processes composing one managed runtime. */
function runtimePids(kids: AvaChildrenView): number[] {
	return kids.entries.map((entry) => entry.pid).sort((a, b) => a - b)
}

async function audit(
	expectation: 'none' | 'stored',
	withProviderKey = false
): Promise<AuditView> {
	const view = await control<AuditView>('auditVault', {
		expect: expectation,
		withProviderKey
	})
	expect(view.ok, `vault audit tail: ${view.tail}`).toBe(true)
	return view
}

test.describe.configure({ mode: 'serial' })

test.beforeAll(() => {
	if (!tenantKey) {
		throw new Error(
			'AVA_MEMORY_ACC_TENANT_KEY missing — the runner must start the spec'
		)
	}
})

// ---------------------------------------------------------------------------
// Stage A — cold local install and draft Test
// ---------------------------------------------------------------------------

test('A1: opening Memory shows mode Off and creates no installation or child', async ({
	page
}) => {
	await openMemoryPage(page)
	await expect(
		page.locator('input[name="memory-mode"][value="off"]')
	).toBeChecked()

	const snapshot = await installation()
	expect(snapshot.receiptVersion).toBeNull()
	expect(snapshot.entrypoint).toBeNull()
	expect(snapshot.versions).toEqual([])
	expect(snapshot.markerPresent).toBe(false)

	const kids = await children()
	expect(kids.count).toBe(0)
})

test('A2: a draft Local Test without install permission fails honestly', async ({
	page
}) => {
	await openMemoryPage(page)
	await selectMode(page, 'local')

	const snapshot = await installation()
	await expect(page.locator('#memory-runtime-path')).toHaveValue(
		snapshot.installRoot
	)
	await expect(page.locator('input[type="checkbox"]')).not.toBeChecked()

	await selectSeededModel(page)
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(failureText(page)).toContainText('hindsight is not installed at')

	const after = await installation()
	expect(after.receiptVersion).toBeNull()
	expect(after.versions).toEqual([])
	expect(after.markerPresent).toBe(false)
	expect((await children()).count).toBe(0)

	await page.reload()
	await expect(
		page.locator('input[name="memory-mode"][value="off"]')
	).toBeChecked()
	expect((await savedConfig(page)).mode).toBe('off')
})

test('A3: enabling Install if missing installs the real pinned release and reaches readiness', async ({
	page
}) => {
	test.setTimeout(INSTALL_TIMEOUT)
	await openMemoryPage(page)
	await selectMode(page, 'local')
	await selectSeededModel(page)
	await page.locator('input[type="checkbox"]').check()

	const response = await clickAndAwait(
		page,
		'Test connection',
		'**/api/memory/test'
	)
	const result = (await response.json()) as { ok: boolean; message: string }
	if (!result.ok) {
		for (let i = 0; i < result.message.length; i += 700) {
			console.log(
				`[A3] test result ${i / 700}: ${result.message.slice(i, i + 700)}`
			)
		}
	}
	expect(result.ok, result.message).toBe(true)
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')

	const snapshot = await installation()
	expect(snapshot.receiptVersion).toBe(INITIAL_VERSION)
	expect(snapshot.packageVersion).toBe(INITIAL_VERSION)
	expect(snapshot.versions).toEqual([INITIAL_VERSION])
	expect(snapshot.entrypoint).not.toBeNull()
	expect(snapshot.markerPresent).toBe(false)
})

test('A4: the draft Test leaves saved mode Off and stops the draft-only child', async ({
	page
}) => {
	test.setTimeout(INSTALL_TIMEOUT)
	await openMemoryPage(page)
	await selectMode(page, 'local')
	await selectSeededModel(page)
	await page.locator('input[type="checkbox"]').check()

	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')

	await expect.poll(async () => (await children()).count).toBe(0)
	const snapshot = await installation()
	expect(snapshot.receiptVersion).toBe(INITIAL_VERSION)
	expect((await savedConfig(page)).mode).toBe('off')
})

// ---------------------------------------------------------------------------
// Stage B — Save, persistence, ownership, restart
// ---------------------------------------------------------------------------

test('B1: Save persists the local configuration and owns exactly one managed child', async ({
	page
}) => {
	test.setTimeout(INSTALL_TIMEOUT)
	await openMemoryPage(page)
	await selectMode(page, 'local')
	await selectSeededModel(page)
	await page.locator('input[type="checkbox"]').check()

	const response = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(response.status()).toBe(200)

	await expect(
		page.getByRole('button', { name: 'Check for updates' })
	).toBeVisible()
	const config = await savedConfig(page)
	expect(config.mode).toBe('local')
	expect(config.local.runtimePath).toBe((await installation()).installRoot)
	expect(config.local.installIfMissing).toBe(true)
	expect(config.local.avaProvisioned).toBe(true)
	expect(config.local.model).toEqual({ id: modelId, providerId })

	const kids = await children()
	expect(kids.count).toBeGreaterThan(0)
	expect(kids.lockHolders).toBe(1)
	for (const child of kids.entries) {
		expect(child.llmBaseUrlOk).toBe(true)
		expect(child.llmModelOk).toBe(true)
		expect(child.llmKeyOk).toBe(true)
		expect(child.llmProviderOk).toBe(true)
		expect(child.dbUrlOk).toBe(true)
		expect(child.secretsAbsent).toBe(true)
	}
})

test('B2: repeated Test/Save reuse the same healthy owned process', async ({
	page
}) => {
	await openMemoryPage(page)
	const before = runtimePids(await children())

	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')

	// Edits clear stale connection feedback; the path is restored.
	const installRoot = (await installation()).installRoot
	await page.locator('#memory-runtime-path').fill(installRoot)
	await expect(successText(page)).toBeHidden()

	const saveResponse = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(saveResponse.status()).toBe(200)

	const after = await children()
	expect(after.lockHolders).toBe(1)
	expect(runtimePids(after)).toEqual(before)
})

test('B3: restarting ava reuses the existing installation without reinstalling', async ({
	page
}) => {
	await openMemoryPage(page)
	const first = runtimePids(await children())
	expect(first.length).toBeGreaterThan(0)

	const restart = await control<RestartAvaView>('restartAva')
	expect(restart.childGoneAfterStop).toBe(true)
	expect(restart.restarted).toBe(true)

	await expect.poll(async () => (await children()).count).toBeGreaterThan(0)
	const restartedKids = await children()
	expect(restartedKids.lockHolders).toBe(1)
	expect(runtimePids(restartedKids)).not.toEqual(first)

	const snapshot = await installation()
	// The restarted runtime must be connection-ready before the update
	// stages begin; this also proves the boot transition finished.
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')
	expect(snapshot.packageVersion).toBe(INITIAL_VERSION)
	expect(snapshot.versions).toEqual([INITIAL_VERSION])

	await page.reload()
	await expect(
		page.locator('input[name="memory-mode"][value="local"]')
	).toBeChecked()
	await expect(page.locator('#memory-model button')).toContainText(modelId)
	await expect(
		page.getByRole('button', { name: 'Check for updates' })
	).toBeVisible()
})

// ---------------------------------------------------------------------------
// Stage C — check, release helper, deterministic rollback, real upgrade
// ---------------------------------------------------------------------------

test('C1: Check is read-only and reports the available update with its release link', async ({
	page
}) => {
	await openMemoryPage(page)
	const before = runtimePids(await children())

	await clickAndAwait(page, 'Check for updates', '**/api/memory/updates/check')
	await expect(
		page.getByText(`Update available: ${INITIAL_VERSION} → ${TARGET_VERSION}`)
	).toBeVisible()

	// Check is replaced by exactly one Update action for the target.
	await expect(
		page.getByRole('button', { name: `Update to ${TARGET_VERSION}` })
	).toHaveCount(1)
	await expect(
		page.getByRole('button', { name: 'Check for updates' })
	).toBeHidden()

	const releaseLink = page.locator(`a[href="${OFFICIAL_RELEASE_URL}"]`)
	await expect(releaseLink).toBeVisible()
	const rel = await releaseLink.getAttribute('rel')
	expect(rel).toContain('noopener')
	expect(rel).toContain('noreferrer')

	// Read-only: the owned child and receipt are untouched.
	const after = await children()
	expect(after.lockHolders).toBe(1)
	expect(runtimePids(after)).toEqual(before)
	expect((await installation()).receiptVersion).toBe(INITIAL_VERSION)
})

test('C2: a controlled failing candidate restores the real 1.2.3 runtime and its state', async ({
	page
}) => {
	test.setTimeout(INSTALL_TIMEOUT)
	await openMemoryPage(page)
	await control('injectRollback')
	const beforeFingerprints = (
		await control<{ fingerprints: { path: string; mtimeMs: number }[] }>(
			'rollbackOutcome'
		)
	).fingerprints
	expect(beforeFingerprints.length).toBeGreaterThan(0)

	// The Update action only exists after a Check on the saved runtime.
	await clickAndAwait(page, 'Check for updates', '**/api/memory/updates/check')
	await expect(
		page.getByRole('button', { name: `Update to ${TARGET_VERSION}` })
	).toBeVisible()

	const response = await clickAndAwait(
		page,
		`Update to ${TARGET_VERSION}`,
		'**/api/memory/updates/apply'
	)
	const outcomeBody = (await response.json()) as {
		result: { ok: boolean; message: string }
		version?: string
	}
	// The runner's stdout carries the full text; Playwright elides it.
	for (let i = 0; i < outcomeBody.result.message.length; i += 700) {
		console.log(
			`[C2] apply result ${i / 700}: ${outcomeBody.result.message.slice(i, i + 700)}`
		)
	}
	await expect(failureText(page)).toContainText(
		`Update to ${TARGET_VERSION} failed`
	)

	const outcome = await control<RollbackOutcomeView>('rollbackOutcome')
	expect(outcome.receiptVersion).toBe(INITIAL_VERSION)
	// The restore rewrote every watched pg0 file: all mtimes changed.
	for (const before of beforeFingerprints) {
		const after = outcome.fingerprints.find((f) => f.path === before.path)
		expect(
			after,
			`pg0 file not present after restore: ${before.path}`
		).toBeDefined()
		expect(
			after?.mtimeMs !== before.mtimeMs,
			`pg0 file was not restored (same mtime): ${before.path}`
		).toBe(true)
	}

	// The pg0 view is diagnostic context only: it reaches the runner's
	// log and the assertion below, never a verdict of its own.
	const pg0 =
		await control<import('./lib/control-types').Pg0InspectView>('pg0Inspect')
	console.log(`[C2] pg0 after failed apply: ${JSON.stringify(pg0)}`)
	const restored = await children()
	expect(
		restored.count,
		`apply message: ${outcomeBody.result.message}; pg0: ${JSON.stringify(pg0)}`
	).toBeGreaterThan(0)
	expect(restored.lockHolders).toBe(1)
	expect(
		restored.entries.every((entry) => entry.dbUrlOk && entry.llmModelOk)
	).toBe(true)
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')

	await control('clearRollback')
	const snapshot = await installation()
	expect(snapshot.versions).toEqual([INITIAL_VERSION])
})

test('C3: Update installs the genuine 1.3.0 environment and prunes the old one', async ({
	page
}) => {
	test.setTimeout(INSTALL_TIMEOUT)
	await openMemoryPage(page)
	const old = runtimePids(await children())

	// The Update action only exists after a Check on the saved runtime.
	await clickAndAwait(page, 'Check for updates', '**/api/memory/updates/check')
	await clickAndAwait(
		page,
		`Update to ${TARGET_VERSION}`,
		'**/api/memory/updates/apply'
	)
	await expect(
		page.getByText(`Updated to Hindsight ${TARGET_VERSION} and connected.`)
	).toBeVisible()

	const snapshot = await installation()
	expect(snapshot.receiptVersion).toBe(TARGET_VERSION)
	expect(snapshot.packageVersion).toBe(TARGET_VERSION)
	expect(snapshot.versions).toEqual([TARGET_VERSION])
	expect(snapshot.backupDirPresent).toBe(false)
	expect(snapshot.markerPresent).toBe(false)

	const updated = await children()
	expect(updated.count).toBeGreaterThan(0)
	expect(updated.lockHolders).toBe(1)
	expect(runtimePids(updated)).not.toEqual(old)
	expect(
		updated.entries.every(
			(entry) => entry.llmKeyOk && entry.llmProviderOk && entry.secretsAbsent
		)
	).toBe(true)
})

test('C4: after the update Check returns and reports up to date', async ({
	page
}) => {
	await openMemoryPage(page)
	await clickAndAwait(page, 'Check for updates', '**/api/memory/updates/check')
	await expect(page.getByText(`Up to date (${TARGET_VERSION}).`)).toBeVisible()
	await expect(
		page.getByRole('button', { name: `Update to ${TARGET_VERSION}` })
	).toBeHidden()

	await page.reload()
	await expect(
		page.locator('input[name="memory-mode"][value="local"]')
	).toBeChecked()
	await expect(
		page.getByRole('button', { name: 'Check for updates' })
	).toBeVisible()
})

// ---------------------------------------------------------------------------
// Stage D — reuse the installed executable as External HTTP
// ---------------------------------------------------------------------------

test('D1: Save Off stops the managed child and keeps the installation', async ({
	page
}) => {
	await openMemoryPage(page)
	await selectMode(page, 'off')
	const response = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(response.status()).toBe(200)

	await expect.poll(async () => (await children()).count).toBe(0)
	const snapshot = await installation()
	expect(snapshot.packageVersion).toBe(TARGET_VERSION)
	expect(snapshot.versions).toEqual([TARGET_VERSION])
})

test('D2: genuinely keyless external Test and Save succeed with no stored key', async ({
	page
}) => {
	await openMemoryPage(page)
	const keyless = await control<StartExternalView>('startExternal', {
		mode: 'keyless'
	})

	await selectMode(page, 'external')
	await page.locator('#memory-base-url').fill(keyless.origin)
	await expect(page.locator('#memory-api-key')).toHaveAttribute(
		'placeholder',
		'Paste API key (optional)'
	)

	// A successful Test changes nothing.
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')
	expect((await savedConfig(page)).mode).toBe('off')

	const saveResponse = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(saveResponse.status()).toBe(200)

	await page.reload()
	await expect(
		page.locator('input[name="memory-mode"][value="external"]')
	).toBeChecked()
	await expect(page.locator('#memory-base-url')).toHaveValue(keyless.origin)
	await expect(page.locator('#memory-api-key')).toHaveAttribute(
		'placeholder',
		'Paste API key (optional)'
	)

	const config = await savedConfig(page)
	expect(config.mode).toBe('external')
	expect(config.external.baseUrl).toBe(keyless.origin)
	expect(config.external.apiKeySet).toBe(false)

	await audit('none', true)
	const status = await control<ExternalStatusView>('externalStatus')
	expect(status.keyless).toBe('running')
})

test('D3: blank and wrong keys against the protected server fail without persisting', async ({
	page
}) => {
	await openMemoryPage(page)
	const keylessSavedUrl = (await savedConfig(page)).external.baseUrl
	const stopped = await control<StopExternalView>('stopExternal', {
		mode: 'keyless'
	})
	expect(stopped.exited).toBe(true)
	expect(stopped.groupGone).toBe(true)
	expect(stopped.listenerClosed).toBe(true)

	const protectedFixture = await control<StartExternalView>('startExternal', {
		mode: 'protected'
	})
	await selectMode(page, 'external')
	await page.locator('#memory-base-url').fill(protectedFixture.origin)

	// Blank key: Test fails, Save refuses, nothing changes.
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(failureText(page)).toBeVisible()
	const blankSave = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(blankSave.ok()).toBe(false)

	// Wrong key: both fail separately, the ava session survives.
	await page.locator('#memory-api-key').fill('definitely-not-the-test-key')
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(failureText(page)).toBeVisible()
	const wrongSave = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(wrongSave.ok()).toBe(false)

	const config = await savedConfig(page)
	expect(config.mode).toBe('external')
	expect(config.external.baseUrl).toBe(keylessSavedUrl)
	expect(config.external.apiKeySet).toBe(false)

	await audit('none')
	const status = await control<ExternalStatusView>('externalStatus')
	expect(status.protected).toBe('running')
})

test('D4: the correct key saves, is never echoed, and audits as an encrypted vault entry', async ({
	page
}) => {
	await openMemoryPage(page)
	const statusBefore = await control<ExternalStatusView>('externalStatus')
	const protectedUrl = statusBefore.origins.protected
	expect(protectedUrl).toBeTruthy()

	await selectMode(page, 'external')
	await page.locator('#memory-base-url').fill(protectedUrl as string)

	const responseTexts: string[] = []
	page.on('response', async (response) => {
		if (response.url().includes('/api/memory')) {
			try {
				responseTexts.push(await response.text())
			} catch {
				// body already consumed by the app
			}
		}
	})

	// Test accepts the correct key but persists nothing yet.
	await page.locator('#memory-api-key').fill(tenantKey)
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')
	const beforeSave = await savedConfig(page)
	expect(beforeSave.external.baseUrl).not.toBe(protectedUrl)
	expect(beforeSave.external.apiKeySet).toBe(false)

	const saveResponse = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(saveResponse.status()).toBe(200)

	await page.reload()
	await expect(
		page.locator('input[name="memory-mode"][value="external"]')
	).toBeChecked()
	await expect(page.locator('#memory-api-key')).toHaveAttribute(
		'placeholder',
		'Stored — leave blank to keep'
	)
	// Assert without echoing the field's value into the report.
	if ((await page.locator('#memory-api-key').inputValue()) !== '')
		throw new Error('the API key field echoed a stored value')

	const config = await savedConfig(page)
	expect(config.mode).toBe('external')
	expect(config.external.baseUrl).toBe(protectedUrl)
	expect(config.external.apiKeySet).toBe(true)
	expect((await children()).count).toBe(0)

	// No memory response ever echoed the key. Check the raw text
	// without putting the secret into an assertion message.
	for (const text of responseTexts) {
		if (text.includes(tenantKey))
			throw new Error('a memory response echoed the tenant key')
	}
	const body = await rawMemoryBody(page)
	if (body.includes(tenantKey))
		throw new Error('GET /api/memory echoed the stored key')

	await audit('stored', true)
	const statusAfter = await control<ExternalStatusView>('externalStatus')
	expect(statusAfter.protected).toBe('running')
})

test('D5: blank keeps the stored key across Test, Save, and an ava restart', async ({
	page
}) => {
	await openMemoryPage(page)
	// Assert without echoing the field's value into the report.
	if ((await page.locator('#memory-api-key').inputValue()) !== '')
		throw new Error('the API key field echoed a stored value')

	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')
	const saveResponse = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(saveResponse.status()).toBe(200)
	expect((await savedConfig(page)).external.apiKeySet).toBe(true)

	// A wrong key in Test fails and does not overwrite the stored one.
	await page.locator('#memory-api-key').fill('definitely-not-the-test-key')
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(failureText(page)).toBeVisible()
	expect((await savedConfig(page)).external.apiKeySet).toBe(true)

	await page.locator('#memory-api-key').fill('')
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')

	const restart = await control<RestartAvaView>('restartAva')
	expect(restart.restarted).toBe(true)

	await openMemoryPage(page)
	await expect(
		page.locator('input[name="memory-mode"][value="external"]')
	).toBeChecked()
	await expect(page.locator('#memory-api-key')).toHaveAttribute(
		'placeholder',
		'Stored — leave blank to keep'
	)
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')

	await audit('stored')
})

test('D6: removing the stored external key takes effect immediately', async ({
	page
}) => {
	await openMemoryPage(page)
	const status = await control<ExternalStatusView>('externalStatus')
	const protectedUrl = status.origins.protected
	expect(protectedUrl).toBeTruthy()

	const remove = page.getByRole('button', { name: 'Remove stored API key' })
	await expect(remove).toBeVisible()
	let deletes = 0
	const pageErrors: string[] = []
	page.on('request', (req) => {
		if (req.method() === 'DELETE' && req.url().includes('/api/memory/api-key'))
			deletes++
	})
	page.on('pageerror', (err) => pageErrors.push(err.message))

	// Cancel makes no request; the stored key survives.
	await remove.click()
	await page.getByRole('button', { name: 'Cancel', exact: true }).click()
	await expect(page.getByRole('alertdialog')).toBeHidden()
	expect(deletes).toBe(0)
	expect((await savedConfig(page)).external.apiKeySet).toBe(true)

	// Confirm deletes immediately: 204, indicator gone, no vault entry.
	const deleteDone = page.waitForResponse((response) =>
		response.url().includes('/api/memory/api-key')
	)
	await remove.click()
	await page.getByRole('button', { name: 'Remove key', exact: true }).click()
	// Surface a page error or a missing request in seconds, not the test timeout.
	await expect
		.poll(
			async () => {
				if (pageErrors.length > 0) throw new Error(pageErrors.join(' | '))
				return deletes
			},
			{ message: 'the removal request never fired', timeout: 10_000 }
		)
		.toBe(1)
	const deleteResponse = await deleteDone
	expect(deleteResponse.status()).toBe(204)
	expect(deletes).toBe(1)
	expect((await savedConfig(page)).external.apiKeySet).toBe(false)
	await expect(remove).toBeHidden()
	await expect(page.locator('#memory-api-key')).toHaveAttribute(
		'placeholder',
		'Paste API key (optional)'
	)
	await audit('none')

	// The protected server rejects the now-keyless request without
	// expiring the ava session.
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(failureText(page)).toBeVisible()
	expect((await savedConfig(page)).mode).toBe('external')

	// A genuinely keyless fixture accepts it with no stored key.
	const keyless = await control<StartExternalView>('startExternal', {
		mode: 'keyless'
	})
	await page.locator('#memory-base-url').fill(keyless.origin)
	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(successText(page)).toContainText('Connected — Hindsight API 1.')
	const saveResponse = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(saveResponse.status()).toBe(200)
	expect((await savedConfig(page)).external.apiKeySet).toBe(false)
	await audit('none')

	// A deliberately supplied replacement stores a key again.
	await page.locator('#memory-base-url').fill(protectedUrl as string)
	await page.locator('#memory-api-key').fill(tenantKey)
	const reSave = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(reSave.status()).toBe(200)
	expect((await savedConfig(page)).external.apiKeySet).toBe(true)
	await audit('stored')
})

test('D7: unreachable target fails Save; Save Off needs no connection', async ({
	page
}) => {
	await openMemoryPage(page)
	const stopped = await control<StopExternalView>('stopExternal', {
		mode: 'protected'
	})
	expect(stopped.exited).toBe(true)

	await clickAndAwait(page, 'Test connection', '**/api/memory/test')
	await expect(failureText(page)).toBeVisible()
	const failedSave = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(failedSave.ok()).toBe(false)

	await selectMode(page, 'off')
	const offSave = await clickAndAwait(page, 'Save', SAVE_URL)
	expect(offSave.status()).toBe(200)

	const config = await savedConfig(page)
	expect(config.mode).toBe('off')
	expect(config.external.apiKeySet).toBe(false)
})
