import { defineConfig } from '@playwright/test'

/**
 * Dedicated configuration for the opt-in Memory runtime acceptance
 * journey. Never discovered by `bun run test:e2e` (that suite scans
 * tests/e2e/specs); only the acceptance runner starts it, with its
 * own private UI origin, control channel, and artifact directory —
 * no webServer, no reuseExistingServer, so an occupied endpoint can
 * never be silently attached to.
 */
const uiOrigin = process.env.AVA_MEMORY_ACC_UI_ORIGIN
const artifacts = process.env.AVA_MEMORY_ACC_ARTIFACTS

if (!uiOrigin || !artifacts) {
	throw new Error(
		'playwright.memory.config.ts is driven by the acceptance runner - run it via "just memory-acceptance" (bun ui/web/tests/e2e/memory/run.ts)'
	)
}

export default defineConfig({
	testDir: 'tests/e2e/memory',
	testMatch: /memory-journey\.spec\.ts/,
	fullyParallel: false,
	workers: 1,
	retries: 0,
	reporter: [['line']],
	outputDir: artifacts,
	timeout: 15 * 60_000,
	expect: { timeout: 30_000 },
	use: {
		baseURL: uiOrigin,
		// Secret-bearing traces/screenshots/videos stay off; artifacts
		// are private to the run root and removed at teardown.
		trace: 'off',
		screenshot: 'off',
		video: 'off'
	}
})
