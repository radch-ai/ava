import adapter from '@sveltejs/adapter-static'
import { sveltekit } from '@sveltejs/kit/vite'
import tailwindcss from '@tailwindcss/vite'
import { playwright } from '@vitest/browser-playwright'
import { defineConfig } from 'vitest/config'

const unitTest = Boolean(process.env.VITEST)

// Where the dev/preview servers proxy /api and /ws to (the client stays
// same-origin): derived from the ava binary's listen address — the same
// AVA_ADDR `just run-dev` reads. An empty host (= all interfaces) connects
// via localhost; the fallback mirrors the binary's default.
const avaAddr = process.env.AVA_ADDR || ':8080'
const backendOrigin = `http://${avaAddr.startsWith(':') ? `localhost${avaAddr}` : avaAddr}`
const backendProxy = {
	// The API keeps the browser's Host: OAuth callbacks are chosen from the
	// page a sign-in starts at, not from the listen address.
	'/api': { target: backendOrigin },
	'/ws': { target: backendOrigin, ws: true }
}
const proxy = unitTest ? {} : { proxy: backendProxy }

export default defineConfig(({ mode }) => {
	const useProxy = !unitTest && mode !== 'tauri'
	const runtimeProxy = useProxy ? proxy : {}
	return {
		envDir: false,
		plugins: [
			tailwindcss(),
			sveltekit({
				adapter: adapter(
					mode === 'tauri'
						? { pages: 'build-tauri', fallback: 'index.html' }
						: { fallback: '200.html' }
				),
				compilerOptions: {
					runes: ({ filename }) =>
						filename.includes('node_modules') ? undefined : true
				}
			})
		],
		server: runtimeProxy,
		preview: {
			host: '127.0.0.1',
			port: 4173,
			strictPort: true,
			...runtimeProxy
		},
		test: {
			expect: { requireAssertions: true },
			projects: [
				{
					extends: './vite.config.ts',
					test: {
						name: 'client',
						browser: {
							enabled: true,
							viewport: { width: 1280, height: 720 },
							provider: playwright(),
							instances: [{ browser: 'chromium', headless: true }]
						},
						include: ['tests/unit/**/*.svelte.{test,spec}.{js,ts}']
					}
				},

				{
					extends: './vite.config.ts',
					test: {
						name: 'server',
						environment: 'node',
						setupFiles: ['tests/setup/fetch-base.ts'],
						include: ['tests/unit/**/*.{test,spec}.{js,ts}'],
						exclude: ['tests/unit/**/*.svelte.{test,spec}.{js,ts}']
					}
				}
			]
		}
	}
})
