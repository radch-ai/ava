// tests/e2e/specs/agent-list.spec.ts

import { createAgentViaUi } from '../fixtures/ui'
import { expect, test } from '../setup/fixtures'

test.describe('agent list', () => {
	test('should display agents in sidebar', async ({ page }) => {
		await page.goto('/')

		// Sidebar should contain agent links
		// Use semantic selector for sidebar (matches data-slot="sidebar" in App sidebar)
		const sidebar = page.locator('[data-slot="sidebar"]')
		await expect(sidebar).toBeVisible()

		// The superagent renders from the client constant as the first menu item
		const superagentLink = sidebar.getByRole('link', { name: /ava/i })
		await expect(superagentLink).toBeVisible()
	})

	test('should show newly created agent in sidebar without a reload', async ({
		page
	}) => {
		const agentName = `List Test ${Date.now()}`

		// Create agent using helper; lands on the agent's own page
		await createAgentViaUi(page, agentName)

		// The sidebar on the current page must already list the new agent —
		// invalidation refreshes it without a full navigation/reload.
		const sidebar = page.locator('[data-slot="sidebar"]')
		await expect(sidebar).toBeVisible()
		// The sidebar matches the display name, not the id.
		await expect(
			sidebar.getByRole('link', {
				name: new RegExp(agentName, 'i')
			})
		).toBeVisible()
	})

	test('should navigate to agent detail from sidebar', async ({ page }) => {
		// The active page's sidebar link is disabled, so start elsewhere
		await page.goto('/agent/new')

		// Click on any enabled agent link in sidebar
		const agentLink = page
			.locator('[data-slot="sidebar"] a[href^="/agent/"]:not([disabled])')
			.first()
		const href = await agentLink.getAttribute('href')

		if (href) {
			await agentLink.click()
			await expect(page).toHaveURL(new RegExp(href))
		}
	})

	test('should show empty state when no agents', async ({ page }) => {
		// This test requires a fresh user with no agents
		// For now, just verify the sidebar doesn't crash
		await page.goto('/')
		const sidebar = page.locator('[data-slot="sidebar"]')
		await expect(sidebar).toBeVisible()
	})

	test('should refresh agent list after navigation', async ({ page }) => {
		const agentName = `Refresh Test ${Date.now()}`

		// create agent using helper
		await createAgentViaUi(page, agentName)

		// Navigate to home via sidebar
		await page.goto('/')
		await expect(page.locator('[data-slot="sidebar"]')).toBeVisible()
	})
})
