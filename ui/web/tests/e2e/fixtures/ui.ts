/**
 * tests/e2e/fixtures/ui.ts
 *
 * Shared UI helpers for the specs that drive the agent surfaces: the
 * create-agent form and the agent configuration sheet.
 */
import type { Locator, Page } from '@playwright/test'
import { expect } from '../setup/fixtures'

/** Create an agent through the UI; answers the id the server minted. */
export async function createAgentViaUi(
	page: Page,
	name: string
): Promise<string> {
	await page.goto('/agent/new')
	await page.getByLabel(/name/i).fill(name)
	const created = page.waitForResponse(
		(response) =>
			response.url().endsWith('/api/agent') &&
			response.request().method() === 'POST'
	)
	await page.getByRole('button', { name: 'Create Agent' }).click()
	const { id } = (await (await created).json()) as { id: string }
	await expect(page).toHaveURL(new RegExp(`/agent/${id}$`))
	return id
}

/** Open the agent config sheet on its Tools tab. */
export async function openToolsPanel(page: Page): Promise<Locator> {
	await page.getByRole('button', { name: 'Open agent configuration' }).click()
	const sheet = page.getByRole('dialog', { name: /agent configuration/i })
	await expect(sheet).toBeVisible({ timeout: 10000 })
	await sheet.getByRole('button', { name: 'Tools' }).click()
	return sheet
}
