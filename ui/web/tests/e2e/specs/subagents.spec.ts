// The subagent management surface: the app-sidebar entry, the
// management sidebar, in-page creation, edition persistence, and delete.
// A unique display name keeps repeated runs valid against the real
// backend (which has no seeded subagents).
import type { Response } from '@playwright/test'
import { createAgentViaUi, openToolsPanel } from '../fixtures/ui'
import { expect, test } from '../setup/fixtures'

async function createdSubagentId(response: Response): Promise<string> {
	const body: unknown = await response.json()
	if (
		body &&
		typeof body === 'object' &&
		'id' in body &&
		typeof body.id === 'string'
	) {
		return body.id
	}
	throw new Error('subagent create response carried no id')
}

test.describe('subagent management', () => {
	test('manages a subagent end to end', async ({ page }) => {
		const name = `Subagent ${Date.now()}`

		// The app sidebar entry sits below New Agent.
		await page.goto('/')
		const manage = page.getByRole('link', { name: 'Manage Subagents' })
		await expect(manage).toBeVisible()
		await expect(page.getByText('Agents', { exact: true })).toBeVisible()

		await manage.click()
		await expect(page).toHaveURL(/\/subagents$/)
		await expect(page.getByText('Subagents', { exact: true })).toBeVisible()

		// Create through the in-page form — never a sheet.
		await page.getByRole('button', { name: 'Add new subagent' }).click()
		await expect(page).toHaveURL(/\/subagents\/new$/)
		await expect(
			page.getByRole('heading', { name: 'New Subagent' })
		).toBeVisible()
		await expect(page.getByRole('dialog')).toHaveCount(0)

		// Subagent surfaces carry no heartbeat/cron/user-context panels.
		await expect(page.getByRole('button', { name: /heartbeat/i })).toHaveCount(
			0
		)
		await expect(page.getByRole('button', { name: /cron jobs/i })).toHaveCount(
			0
		)
		await expect(
			page.getByRole('button', { name: /user context/i })
		).toHaveCount(0)

		await page.getByLabel('Name', { exact: true }).fill(name)
		const created = page.waitForResponse(
			(response) =>
				response.url().endsWith('/api/subagent') &&
				response.request().method() === 'POST'
		)
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Finds sources and returns cited findings')
		await page.getByRole('button', { name: 'Create Subagent' }).click()
		const { id } = (await (await created).json()) as { id: string }

		await expect(page).toHaveURL(new RegExp(`/subagents/${id}$`))
		await expect(page.getByRole('heading', { name })).toBeVisible()
		await expect(page.getByLabel('Name', { exact: true })).toHaveValue(name)
		await expect(page.getByRole('link', { name })).toBeVisible()

		// Available to: the team read includes Ava, and its toggle persists on
		// its own — no configuration save, no confirmation.
		await expect(
			page.getByRole('heading', { name: 'Available to' })
		).toBeVisible()
		await expect(
			page.getByText(new RegExp(`can call ${name} in their team`))
		).toBeVisible()
		// The team column sits beside the configuration box, never above or
		// taller than it.
		const editorBox = await page
			.locator('main div.rounded-lg.border')
			.first()
			.boundingBox()
		const usedByBox = await page
			.locator('section[aria-labelledby="available-to-heading"]')
			.boundingBox()
		if (!editorBox || !usedByBox) throw new Error('layout boxes not rendered')
		expect(usedByBox.x).toBeGreaterThan(editorBox.x + editorBox.width - 1)
		expect(usedByBox.height).toBeLessThanOrEqual(editorBox.height)
		await expect(
			page.getByRole('switch', { name: `Use Ava in ${name}` })
		).not.toBeChecked()
		await page.getByRole('switch', { name: `Use Ava in ${name}` }).click()
		await expect(
			page.getByRole('switch', { name: `Use Ava in ${name}` })
		).toBeChecked()
		await page.reload()
		await expect(
			page.getByRole('switch', { name: `Use Ava in ${name}` })
		).toBeChecked()
		await page.getByRole('switch', { name: `Use Ava in ${name}` }).click()
		await expect(
			page.getByRole('switch', { name: `Use Ava in ${name}` })
		).not.toBeChecked()

		// Edit one field and save: the PATCH carries only that field.
		await page.getByRole('button', { name: 'Operating Instructions' }).click()
		const instructions = page.getByPlaceholder(/operating rules/i)
		await instructions.fill('Cite every source')
		const saved = page.waitForResponse(
			(response) =>
				response.url().includes(`/api/subagent/${id}/config`) &&
				response.request().method() === 'PATCH'
		)
		await page.getByRole('button', { name: 'Save' }).click()
		expect((await saved).status()).toBe(200)

		// The edit survives a reload: it was persisted, not just displayed.
		await page.reload()
		await page.getByRole('button', { name: 'Operating Instructions' }).click()
		await expect(page.getByPlaceholder(/operating rules/i)).toHaveValue(
			'Cite every source'
		)

		// Delete from the sidebar row, behind the confirmation dialog.
		await page.getByRole('button', { name: `Actions for ${name}` }).click()
		await page.getByRole('menuitem', { name: 'Delete' }).click()
		await expect(
			page.getByRole('alertdialog', { name: `Delete ${name}?` })
		).toBeVisible()
		await page.getByRole('button', { name: 'Delete subagent' }).click()

		await expect(page.getByRole('link', { name })).toHaveCount(0)
		await expect(page).toHaveURL(/\/subagents$/)
	})

	test('keeps the app sidebar stable across management views', async ({
		page
	}) => {
		await page.goto('/')
		const collapse = page.getByRole('button', { name: /collapse sidebar/i })
		const expand = page.getByRole('button', { name: /expand sidebar/i })
		await expect(collapse.first()).toBeVisible()

		// Enter plugins: the app sidebar makes room for the view's own one.
		await page.locator('a[href="/plugins/catalog"]').click()
		await expect(page).toHaveURL(/\/plugins\/catalog$/)
		await expect(expand.first()).toBeVisible()

		// Switch straight to subagents: it must stay collapsed.
		await page.locator('a[href="/subagents"]').click()
		await expect(page).toHaveURL(/\/subagents$/)
		await expect(expand.first()).toBeVisible()

		// A manual expand is the user's call and survives the next switch.
		await expand.first().click()
		await expect(collapse.first()).toBeVisible()
		await page.locator('a[href="/plugins/catalog"]').click()
		await expect(page).toHaveURL(/\/plugins\/catalog$/)
		await expect(collapse.first()).toBeVisible()

		// Leaving for a normal page restores the persisted preference.
		await page.locator('a[href="/agent/_superagent"]').click()
		await expect(page).toHaveURL(/\/agent\/_superagent$/)
		await expect(collapse.first()).toBeVisible()
	})

	test('surfaces the blank-name rejection from the server', async ({
		page
	}) => {
		await page.goto('/subagents/new')

		await page.getByLabel(/name/i).fill('   ')
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		await expect(page).toHaveURL(/\/subagents\/new$/)
		await expect(page.getByText('Subagent name is required')).toBeVisible()
	})

	test('rejects a duplicate subagent name', async ({ page }) => {
		const name = `Duplicate Subagent ${Date.now()}`

		await page.goto('/subagents/new')
		await page.getByLabel(/name/i).fill(name)
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		await page.getByRole('button', { name: 'Create Subagent' }).click()
		await expect(page).toHaveURL(/\/subagents\/[0-9a-f-]{36}$/)

		await page.goto('/subagents/new')
		await page.getByLabel(/name/i).fill(name)
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		await page.getByRole('button', { name: 'Create Subagent' }).click()

		await expect(page).toHaveURL(/\/subagents\/new$/)
		await expect(page.getByText(/already exists/i)).toBeVisible()
	})

	test('subagent tool settings are owner-local and live', async ({ page }) => {
		const name = `Tools Subagent ${Date.now()}`

		// Create the subagent through the UI; the server mints its id.
		await page.goto('/subagents/new')
		await page.getByLabel('Name', { exact: true }).fill(name)
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Finds sources and returns cited findings')
		const created = page.waitForResponse(
			(response) =>
				response.url().endsWith('/api/subagent') &&
				response.request().method() === 'POST'
		)
		await page.getByRole('button', { name: 'Create Subagent' }).click()
		const { id } = (await (await created).json()) as { id: string }
		await expect(page).toHaveURL(new RegExp(`/subagents/${id}$`))

		// The Tools panel is live: one switch writes its own preference
		// with no Save, and the builtin starts inherited.
		await page.getByRole('button', { name: 'Tools', exact: true }).click()
		const sw = page.getByRole('switch', {
			name: 'Enable DuckDuckGo Search for this agent'
		})
		await expect(sw).toHaveAttribute('aria-checked', 'true')
		const saved = page.waitForResponse(
			(response) =>
				response.request().method() === 'PATCH' &&
				response.url().includes(`/api/subagent/${id}/tools/`)
		)
		await sw.click()
		await saved
		await expect(sw).toHaveAttribute('aria-checked', 'false')

		// Reload proves persistence without any configuration Save.
		await page.reload()
		await page.getByRole('button', { name: 'Tools', exact: true }).click()
		await expect(
			page.getByRole('switch', {
				name: 'Enable DuckDuckGo Search for this agent'
			})
		).toHaveAttribute('aria-checked', 'false')

		// Membership is independent of tool preferences.
		await page.getByRole('switch', { name: `Use Ava in ${name}` }).click()
		await expect(
			page.getByRole('switch', { name: `Use Ava in ${name}` })
		).toBeChecked()
		await expect(
			page.getByRole('switch', {
				name: 'Enable DuckDuckGo Search for this agent'
			})
		).toHaveAttribute('aria-checked', 'false')

		// Same display name, different owner kind: the agent still
		// inherits the builtin, so the subagent's opt-out never crossed
		// the boundary.
		await createAgentViaUi(page, name)
		const sheet = await openToolsPanel(page)
		await expect(
			sheet.getByRole('switch', {
				name: 'Enable DuckDuckGo Search for this agent'
			})
		).toHaveAttribute('aria-checked', 'true')
	})

	test('configures a model override, clears it back to inherit, and guards unsaved edits', async ({
		page
	}) => {
		const name = `Model Subagent ${Date.now()}`

		// A new subagent inherits the calling agent's model: the box is
		// checked and the picker is disabled.
		await page.goto('/subagents/new')
		await page.getByLabel('Name', { exact: true }).fill(name)
		const modelsLoaded = page.waitForResponse('**/api/models')
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await modelsLoaded
		await page
			.getByPlaceholder(/research unfamiliar topics/i)
			.fill('Researches topics')
		const inherit = page.getByLabel(/Use the calling agent's model/i)
		const picker = page.getByRole('combobox')
		await expect(inherit).toBeChecked()
		await expect(picker).toBeDisabled()

		// Unchecking enables the picker but restores no selection: Save
		// blocks with the validation message until a model is chosen.
		await inherit.click()
		await expect(inherit).not.toBeChecked()
		await expect(picker).toBeEnabled()
		await page.getByRole('button', { name: 'Create Subagent' }).click()
		await expect(
			page.getByText(/select a model, or use the calling agent/i)
		).toBeVisible()
		await expect(page).toHaveURL(/\/subagents\/new$/)

		await picker.click()
		const options = page.getByRole('option')
		await options
			.first()
			.waitFor({ state: 'visible', timeout: 2000 })
			.catch(() => {})
		test.skip(
			(await options.count()) === 0,
			'Requires a provider with at least one configured model'
		)
		const picked = (await options.first().textContent())?.trim() ?? ''
		expect(picked).not.toBe('')
		await options.first().click()
		await expect(picker).toHaveText(picked)

		const created = page.waitForResponse(
			(response) =>
				response.url().endsWith('/api/subagent') &&
				response.request().method() === 'POST'
		)
		await page.getByRole('button', { name: 'Create Subagent' }).click()
		const response = await created
		expect(response.status()).toBe(201)
		const id = await createdSubagentId(response)
		await expect(page).toHaveURL(new RegExp(`/subagents/${id}$`))

		// The override persisted: unchecked box, enabled picker showing the
		// chosen model, also after a reload.
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await expect(inherit).not.toBeChecked()
		await expect(picker).toBeEnabled()
		await expect(picker).toHaveText(picked)
		await page.reload()
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await expect(inherit).not.toBeChecked()
		await expect(picker).toHaveText(picked)

		// An unsaved edit trips the guard: Cancel opens the discard dialog
		// and Keep Editing stays on the page with the edit intact.
		await inherit.click()
		await expect(inherit).toBeChecked()
		await expect(picker).toBeDisabled()
		await page.getByRole('button', { name: 'Cancel' }).click()
		const discard = page.getByRole('alertdialog')
		await expect(discard).toBeVisible()
		await expect(discard).toContainText('Discard unsaved changes?')
		await page.getByRole('button', { name: 'Keep Editing' }).click()
		await expect(discard).toHaveCount(0)
		await expect(inherit).toBeChecked()

		// Save sends the cleared override as null and the inherited label
		// survives a reload.
		const saved = page.waitForResponse(
			(response) =>
				response.url().includes(`/api/subagent/${id}/config`) &&
				response.request().method() === 'PATCH'
		)
		await page.getByRole('button', { name: 'Save' }).click()
		const savedResponse = await saved
		expect(savedResponse.status()).toBe(200)
		await page.reload()
		await page.getByRole('button', { name: 'Calling agents' }).click()
		await expect(inherit).toBeChecked()
		await expect(picker).toBeDisabled()
		await expect(picker).toHaveText('Select model')
	})
})
