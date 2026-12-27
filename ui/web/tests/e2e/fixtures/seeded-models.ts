// tests/e2e/fixtures/seeded-models.ts
import type { APIRequestContext } from '@playwright/test'
import { expect } from '../setup/fixtures'

type SeededProvider = { id: string; name: string }

/**
 * First live model id of every provider seeded from AVA_DEV_* (names
 * `Dev (…)`), read through the API. Fails with a setup hint when the stack
 * booted unseeded.
 */
export async function seededModelIds(
	request: APIRequestContext
): Promise<string[]> {
	const providers = (await (await request.get('/api/providers')).json())
		.providers as SeededProvider[]
	const seeded = providers.filter((p) => p.name.startsWith('Dev ('))
	expect(
		seeded.length,
		'no seeded providers: the stack booted without AVA_DEV_* (see .env.example)'
	).toBeGreaterThan(0)
	const ids: string[] = []
	for (const provider of seeded) {
		const models = (
			await (await request.get(`/api/providers/${provider.id}/models`)).json()
		).systemModels as string[]
		expect(models.length, `${provider.name} lists no models`).toBeGreaterThan(0)
		ids.push(models[0])
	}
	return ids
}
