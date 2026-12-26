/**
 * Playwright test fixtures.
 *
 * Re-exports the base Playwright test so specs share a single import point.
 * Every test starts authenticated: the fixture exchanges `AVA_UI_TOKEN` for
 * the `ava_session` cookie via `context.request` (shared cookie jar), so
 * specs enter the app directly instead of landing on the login page.
 *
 * The exchange happens at the test's own `baseURL`, so a spec that opens
 * the app through another loopback name gets a cookie for that origin.
 */

import { type APIRequestContext, test as base } from '@playwright/test'

/** Exchange `AVA_UI_TOKEN` for a session cookie at the test origin. */
export async function exchangeUiToken(
	request: APIRequestContext,
	baseURL: string | undefined
): Promise<void> {
	const token = process.env.AVA_UI_TOKEN
	if (!token) {
		throw new Error(
			'Playwright UI tests require AVA_UI_TOKEN. Run `just test-ui-e2e`.'
		)
	}
	if (!baseURL) {
		throw new Error(
			'e2e needs a baseURL to exchange the UI token at the page origin'
		)
	}
	const origin = new URL(baseURL).origin
	const res = await request.post(`${origin}/api/auth/exchange`, {
		data: { token }
	})
	if (!res.ok()) {
		throw new Error(
			`UI token exchange failed at ${origin}: ${res.status()} ${res.statusText()}`
		)
	}
}

export const test = base.extend<{
	/** Exchanged once per test; `context.request` shares the cookie jar. */
	session: undefined
}>({
	session: [
		async ({ context, baseURL }, use) => {
			await exchangeUiToken(context.request, baseURL)
			await use(undefined)
		},
		{ auto: true }
	]
})

export { expect } from '@playwright/test'
