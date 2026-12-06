// tests/e2e/specs/agent-create.spec.ts
import { expect, test } from '../setup/fixtures'

const UUID_URL =
	/\/agent\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/

test.describe('agent creation', () => {
	test.beforeEach(async ({ page }) => {
		await page.goto('/agent/new')
	})

	test('should display new agent form', async ({ page }) => {
		await expect(page.getByRole('heading', { name: 'New Agent' })).toBeVisible()
		await expect(page.getByLabel(/name/i)).toBeVisible()
		await expect(
			page.getByRole('button', { name: 'Create Agent' })
		).toBeVisible()
	})

	test('should create agent with minimal required fields', async ({ page }) => {
		const agentName = `Test Agent ${Date.now()}`

		// Fill in required name field
		await page.getByLabel(/name/i).fill(agentName)
		await page.getByRole('button', { name: 'Create Agent' }).click()

		// The server mints the id; the form only knows it from the 201.
		await expect(page).toHaveURL(UUID_URL)
		await expect(page.locator('header').first()).toContainText(agentName)
	})

	test('should create agent with full configuration', async ({ page }) => {
		const agentName = `Full Config Agent ${Date.now()}`

		// Fill all fields
		await page.getByLabel(/name/i).fill(agentName)

		// Personality
		await page.getByRole('button', { name: 'Soul' }).click()
		await page.getByLabel(/personality/i).fill('Helpful and friendly')
		await page.getByLabel(/identity/i).fill('AI assistant')

		// Operating instructions
		await page.getByRole('button', { name: 'Operating Instructions' }).click()
		await page
			.getByPlaceholder(
				"Define operating rules, priorities, and do/don't guidelines..."
			)
			.fill('Always be helpful')

		// Tools context
		await page.getByRole('button', { name: 'Tools' }).click()
		await page
			.getByPlaceholder('E.g., "Calendar: Google Calendar. CRM: HubSpot."')
			.fill('Calendar: Google Calendar')

		await page.getByRole('button', { name: 'Create Agent' }).click()

		// Should navigate to agent detail page
		await expect(page).toHaveURL(UUID_URL)
	})

	test('should show random icon selected by default', async ({ page }) => {
		// Trigger announces the (randomly chosen) default icon in its name
		const iconButton = page.getByRole('button', {
			name: /^Icon: [\w-]+\. Change icon\.$/
		})
		await expect(iconButton).toBeVisible()
		// Icon should have some icon element inside
		await expect(iconButton.locator('svg')).toBeVisible()
	})
})

test.describe('agent creation validation', () => {
	test.beforeEach(async ({ page }) => {
		await page.goto('/agent/new')
	})

	test('surfaces the empty-name rejection from the server', async ({
		page
	}) => {
		await page.getByRole('button', { name: 'Create Agent' }).click()

		// The form posts the blank name; the server's answer is the banner
		await expect(page).toHaveURL(/\/agent\/new/)
		await expect(page.getByText('Agent name is required')).toBeVisible()
	})

	test('should create agents whose names have symbols and double spaces', async ({
		page
	}) => {
		const agentName = `My  Test@Agent! ${Date.now()}`
		await page.getByLabel(/name/i).fill(agentName)
		await page.getByRole('button', { name: 'Create Agent' }).click()

		// Symbols and double spaces are stored as typed.
		await expect(page).toHaveURL(UUID_URL)
		await expect(page.locator('header').first()).toContainText(agentName)
	})

	test('should surface the duplicate-name error without auto-suffixing', async ({
		page
	}) => {
		const baseName = `Duplicate Test ${Date.now()}`

		// Create first agent
		await page.getByLabel(/name/i).fill(baseName)
		await page.getByRole('button', { name: 'Create Agent' }).click()
		await expect(page).toHaveURL(UUID_URL)

		// Create second agent with the same name
		await page.goto('/agent/new')
		await page.getByLabel(/name/i).fill(baseName)
		await page.getByRole('button', { name: 'Create Agent' }).click()

		// The server rejects the duplicate; the user must rename manually
		await expect(page).toHaveURL(/\/agent\/new/)
		await expect(page.getByText(/already exists/i)).toBeVisible()
	})

	test('should trim whitespace from name', async ({ page }) => {
		const name = `  Trimmed Agent ${Date.now()}  `
		await page.getByLabel(/name/i).fill(name)
		await page.getByRole('button', { name: 'Create Agent' }).click()

		// The server stores the trimmed spelling and mints the id.
		await expect(page).toHaveURL(UUID_URL)
		await expect(page.locator('header').first()).toContainText(name.trim())
	})
})
