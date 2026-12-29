import { expect, test } from '@playwright/test'

test('keeps a real session on reload but rejects an HTML session probe', async ({
	page
}) => {
	const token = process.env.AVA_UI_TOKEN
	if (!token) {
		throw new Error(
			'Playwright auth session test requires AVA_UI_TOKEN. Run `just test-ui-e2e`.'
		)
	}
	const conversation = page.getByRole('tab', { name: 'Conversation' })
	await page.goto('/login')
	await page.getByLabel('Access token').fill(token)
	await page.getByRole('button', { name: 'Sign in' }).click()
	await expect(page).toHaveURL(/\/agent\/_superagent$/)
	await expect(conversation).toBeVisible()
	await page.reload()
	await expect(conversation).toBeVisible()

	await page.route('**/api/auth/me', (route) =>
		route.fulfill({
			status: 200,
			contentType: 'text/html',
			body: '<!doctype html><html><body>app</body></html>'
		})
	)
	await page.reload()
	await expect(page).toHaveURL(/\/login$/)
	await expect(page.getByLabel('Access token')).toBeVisible()
})
