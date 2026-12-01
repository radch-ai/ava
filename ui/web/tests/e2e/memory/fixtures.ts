/**
 * Playwright fixtures for the Memory acceptance journey.
 *
 * Same session-exchange convention as the ordinary e2e suite
 * (AVA_UI_TOKEN exchanged for the ava_session cookie through
 * context.request's shared jar), but parameterized from the project's
 * configured baseURL instead of a hardcoded origin — the acceptance
 * runner owns both origins and never borrows a developer server.
 *
 * The `control` helper talks to the runner's private loopback channel
 * for orchestration (restarts, fixture lifecycle, vault audits) and
 * non-secret observations. Credentials are never printed or placed in
 * test titles.
 */

import { test as base, expect } from '@playwright/test'
import type { ControlRequestBody } from './lib/control-types'

const controlOrigin = process.env.AVA_MEMORY_ACC_CONTROL
const controlToken = process.env.AVA_MEMORY_ACC_CONTROL_TOKEN

// Only the acceptance runner starts this journey; a bare invocation
// fails loudly instead of skipping.
if (!controlOrigin || !controlToken) {
	throw new Error(
		'the memory acceptance journey is started by its runner - run it via "just memory-acceptance" (bun ui/web/tests/e2e/memory/run.ts)'
	)
}

/** Invoke one runner control op; throws with the runner's reason. */
export async function control<T>(
	op: ControlRequestBody['op'],
	args: object = {}
): Promise<T> {
	const response = await fetch(`${controlOrigin}/op`, {
		method: 'POST',
		headers: {
			authorization: `Bearer ${controlToken}`,
			'content-type': 'application/json'
		},
		body: JSON.stringify({ op, ...args })
	})
	const body = (await response.json().catch(() => null)) as {
		ok?: boolean
		error?: string
		value?: T
	} | null
	if (!response.ok || !body?.ok) {
		throw new Error(
			`control op '${op}' failed: ${body?.error ?? `HTTP ${response.status}`}`
		)
	}
	return body.value as T
}

export const test = base.extend<{
	/** Exchanged once per test through context.request's shared jar. */
	session: undefined
}>({
	session: [
		async ({ context }, use, testInfo) => {
			const uiToken = process.env.AVA_UI_TOKEN
			if (!uiToken) {
				throw new Error(
					'real-backend memory acceptance needs AVA_UI_TOKEN (the token the runner started the backend with)'
				)
			}
			const baseURL = testInfo.project.use.baseURL
			if (!baseURL) {
				throw new Error(
					'no baseURL configured for the memory acceptance project'
				)
			}
			await context.request.post(`${baseURL}/api/auth/exchange`, {
				data: { token: uiToken }
			})
			await use(undefined)
		},
		{ auto: true }
	]
})

export { expect }
