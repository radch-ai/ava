import { defineConfig } from '@playwright/test'

const expectedAddr = '127.0.0.1:18080'
const expectedRegistry = 'http://127.0.0.1:13519'

if (
	process.env.AVA_ADDR !== expectedAddr ||
	process.env.AVA_MCP_REGISTRY_URL !== expectedRegistry ||
	!process.env.AVA_UI_TOKEN
) {
	throw new Error(
		`Playwright UI tests require the owned real test stack. Run \`just test-ui-e2e\` (expected AVA_ADDR=${expectedAddr}, AVA_MCP_REGISTRY_URL=${expectedRegistry}, and nonempty AVA_UI_TOKEN).`
	)
}

export default defineConfig({
	webServer: {
		command: 'bun --no-env-file run build && bun --no-env-file run preview',
		port: 4173,
		timeout: 180_000,
		reuseExistingServer: false
	},
	testDir: 'tests/e2e/specs',
	workers: 1,
	use: {
		baseURL: 'http://127.0.0.1:4173'
	}
})
