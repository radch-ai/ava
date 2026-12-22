import { setupServer } from 'msw/node'
import { afterAll, beforeAll, describe, expect, it } from 'vitest'
import {
	createSeedData,
	GITHUB_SERVER_ID,
	LOCAL_NOTES_SERVER_ID,
	NOTES_SERVER_ID,
	NOTES_SERVER_INSTRUCTIONS
} from '#lib/mocks/data'
import { createHandlers } from '#lib/mocks/handlers'
import type { ModelEntry } from '#lib/models'

const store = createSeedData()
const server = setupServer(...createHandlers(store))

const BASE = 'http://localhost:8080/api'

// The mock mints opaque ids; the create tests publish them for the
// tests that follow against the same store.
let createdSubagentId = ''

// Send a JSON body the way the client does.
const send = (method: string, path: string, body: string) =>
	fetch(`${BASE}${path}`, {
		method,
		headers: { 'content-type': 'application/json' },
		body
	})

beforeAll(() => {
	server.listen({ onUnhandledFrame: 'error' })
})

afterAll(() => {
	server.close()
})

describe('mock API handlers', () => {
	it('lists agents without the system superagent entry', async () => {
		const res = await fetch(`${BASE}/agents`)
		expect(res.status).toBe(200)
		const body = (await res.json()) as {
			agents: { id: string; name: string; icon: string }[]
		}
		// System ids (the `_` prefix) are excluded from navigation; the
		// list only carries user-created agents.
		expect(body.agents.map((agent) => agent.id)).toEqual([
			'research',
			'scribe',
			'sentinel'
		])
		for (const agent of body.agents) {
			expect(typeof agent.name).toBe('string')
			expect(typeof agent.icon).toBe('string')
		}
	})

	// fetchThread reads one page of the mock thread contract.
	async function fetchThread(query = '') {
		return (await (
			await fetch(`${BASE}/agent/_superagent/thread${query}`)
		).json()) as {
			items: { id: string; role: string }[]
			nextCursor: string | null
			threadId: string
		}
	}

	it('pages a thread in the backend’s wire shape', async () => {
		// Shapes only: the paging semantics (keyset walk, limit rules)
		// are the backend endpoint tests' job. The mock must mirror
		// what the client parses.
		const first = await fetchThread('?limit=10')
		expect(first.threadId).toBe('thread-2')
		expect(first.items.map((item) => item.id)).toEqual([
			'msg-15',
			'msg-16',
			'msg-17',
			'msg-18',
			'msg-19',
			'msg-20',
			'msg-21',
			'msg-22',
			'msg-23',
			'msg-24'
		])
		expect(first.nextCursor).toBe('thread-2:msg-15')

		// An exhausted thread leads with its divider row — keyed by the
		// thread id — and points the cursor at the predecessor.
		const second = await fetchThread('?limit=10&cursor=thread-2:msg-15')
		expect(second.items[0]).toMatchObject({
			id: 'thread-2',
			role: 'divider'
		})
		expect(second.items.at(-1)?.id).toBe('msg-14')
		expect(second.nextCursor).toBe('thread-1:')

		// The chain start answers null: nothing precedes it.
		const third = await fetchThread('?limit=10&cursor=thread-1:')
		expect(third.threadId).toBe('thread-1')
		expect(third.nextCursor).toBeNull()
	})

	it('serves known agents their own empty thread and 404s unknown agents', async () => {
		const empty = (await (
			await fetch(`${BASE}/agent/research/thread`)
		).json()) as {
			items: { id: string }[]
			nextCursor: string | null
			threadId: string
		}
		expect(empty.items).toEqual([])
		expect(empty.nextCursor).toBeNull()
		expect(empty.threadId).toMatch(
			/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
		)
		const missing = await fetch(`${BASE}/agent/ghost/thread`)
		expect(missing.status).toBe(404)
	})

	it('rejects cursors that name no readable row with 400', async () => {
		for (const cursor of ['missing', 'ghost-thread:', 'thread-2:nope']) {
			const res = await fetch(
				`${BASE}/agent/_superagent/thread?cursor=${cursor}`
			)
			expect(res.status).toBe(400)
		}
	})

	it('returns an activity feed for a known agent and 404s for unknown agents', async () => {
		const known = (await (
			await fetch(`${BASE}/agent/research/activity?limit=5`)
		).json()) as {
			items: { id: string; status: string }[]
			nextCursor: string | null
		}
		expect(known.items).toHaveLength(5)
		expect(known.nextCursor).toBeTypeOf('string')
		for (const item of known.items) {
			expect(['running', 'completed', 'failed']).toContain(item.status)
		}

		const superagent = (await (
			await fetch(`${BASE}/agent/_superagent/activity?limit=3`)
		).json()) as {
			items: { id: string }[]
		}
		expect(superagent.items).toHaveLength(3)

		const unknown = await fetch(`${BASE}/agent/ghost/activity`)
		expect(unknown.status).toBe(404)
	})

	it('serves agent configuration and 404s for unknown agents', async () => {
		const res = await fetch(`${BASE}/agent/scribe/config`)
		expect(res.status).toBe(200)
		const detail = (await res.json()) as {
			id: string
			name: string
			icon: string
			soul: { personality: string; identity: string }
			heartbeat: {
				model?: ModelEntry | null
				enabled: boolean
				duration: string
				content: string
			} | null
		}
		expect(detail.id).toBe('scribe')
		expect(detail.icon).toBe('pencil')
		expect(detail.name).toBe('Scribe')
		expect(typeof detail.soul.personality).toBe('string')
		// The body is flat: heartbeat rides beside the config fields —
		// a full config even without a saved row. Scribe has no row:
		// disabled with empty fields and default routing (no model);
		// only the superagent is seeded.
		expect(detail.heartbeat).toEqual({
			model: undefined,
			enabled: false,
			duration: '1hr',
			content: ''
		})

		const superagentRes = await fetch(`${BASE}/agent/_superagent/config`)
		expect(superagentRes.status).toBe(200)
		const superagentDetail = (await superagentRes.json()) as {
			name: string
			heartbeat: {
				model?: ModelEntry | null
				enabled: boolean
				duration: string
			}
			cronJobs?: unknown[]
		}
		expect(superagentDetail.name).toBe('Ava')
		// Seeded enabled on default routing: no model set.
		expect(superagentDetail.heartbeat.model).toBeUndefined()
		expect(superagentDetail.heartbeat.enabled).toBe(true)
		expect(superagentDetail.heartbeat.duration).toBe('30m')
		// Cron jobs are fetched lazily from their own endpoint - the
		// detail body never carries them.
		expect(superagentDetail.cronJobs).toBeUndefined()

		const missing = await fetch(`${BASE}/agent/ghost/config`)
		expect(missing.status).toBe(404)
		const body = (await missing.json()) as { message: string }
		expect(body.message).toContain('not found')
	})

	it('merges PATCHed configuration fields and persists them', async () => {
		const res = await fetch(`${BASE}/agent/scribe/config`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				operatingInstructions: 'Updated instructions',
				soul: { identity: 'New identity' }
			})
		})
		expect(res.status).toBe(200)
		const updated = (await res.json()) as {
			operatingInstructions: string
			soul: { personality: string; identity: string }
		}
		expect(updated.operatingInstructions).toBe('Updated instructions')
		// Shallow merge: a present soul replaces the whole object — the
		// client always sends both sub-fields.
		expect(updated.soul.identity).toBe('New identity')
		expect(updated.soul.personality).toBeUndefined()

		const reread = (await (
			await fetch(`${BASE}/agent/scribe/config`)
		).json()) as {
			operatingInstructions: string
		}
		expect(reread.operatingInstructions).toBe('Updated instructions')
	})

	it('saves heartbeat rows on their own endpoint, not the config patch', async () => {
		const res = await fetch(`${BASE}/agent/scribe/heartbeat`, {
			method: 'PATCH',
			body: JSON.stringify({
				model: null,
				enabled: false,
				duration: '2hr',
				content: 'Rewritten check'
			})
		})
		expect(res.status).toBe(200)
		const detail = (await res.json()) as {
			heartbeat: {
				model: { id: string; providerId: string } | null
				enabled: boolean
				duration: string
				content: string
			}
		}
		expect(detail.heartbeat).toEqual({
			model: null,
			enabled: false,
			duration: '2hr',
			content: 'Rewritten check'
		})

		// The row persists; the config patch never carries it.
		const reread = (await (
			await fetch(`${BASE}/agent/scribe/config`)
		).json()) as {
			heartbeat: { content: string }
		}
		expect(reread.heartbeat.content).toBe('Rewritten check')

		const missing = await fetch(`${BASE}/agent/ghost/heartbeat`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				model: null,
				enabled: false,
				duration: '30m',
				content: ''
			})
		})
		expect(missing.status).toBe(404)
	})

	it('refuses half a model pair on create with 400', async () => {
		const created = await send(
			'POST',
			'/agent/research/cron-jobs',
			'{"time":"09:00","frequency":"daily","model":{"providerId":"p1"},"prompt":"hi"}'
		)
		expect(created.status).toBe(400)
		expect(await created.json()).toEqual({
			message: 'model needs both id and providerId'
		})
	})

	it('refuses a cronExpression on a non-custom frequency with 400', async () => {
		const created = await send(
			'POST',
			'/agent/research/cron-jobs',
			'{"time":"09:00","frequency":"daily","cronExpression":"0 9 * * *","prompt":"hi"}'
		)
		expect(created.status).toBe(400)
		expect(await created.json()).toEqual({
			message: 'cronExpression applies only to frequency "custom"'
		})
	})

	it('refuses the same two shapes on edit with 400', async () => {
		const created = await send(
			'POST',
			'/agent/research/cron-jobs',
			'{"time":"09:00","frequency":"custom","cronExpression":"0 9 * * *","model":null,"prompt":"hi"}'
		)
		expect(created.status).toBe(201)
		const stored: { id: string } = await created.json()
		const stale = await send(
			'PATCH',
			`/agent/research/cron-jobs/${stored.id}`,
			'{"time":"10:00","frequency":"daily","cronExpression":"0 9 * * *","model":null,"prompt":"new"}'
		)
		expect(stale.status).toBe(400)
		expect(await stale.json()).toEqual({
			message: 'cronExpression applies only to frequency "custom"'
		})
		const half = await send(
			'PATCH',
			`/agent/research/cron-jobs/${stored.id}`,
			'{"time":"10:00","frequency":"daily","model":{"id":"m1"},"prompt":"new"}'
		)
		expect(half.status).toBe(400)
		expect(await half.json()).toEqual({
			message: 'model needs both id and providerId'
		})
	})

	it('serves per-row cron endpoints on their own lazy list', async () => {
		// The list starts empty and is fetched on demand.
		const empty = await fetch(`${BASE}/agent/_superagent/cron-jobs`)
		expect(empty.status).toBe(200)
		const emptyBody = (await empty.json()) as { cronJobs: unknown[] }
		expect(emptyBody.cronJobs).toEqual([])

		// Create: the server mints the id.
		const created = await fetch(`${BASE}/agent/_superagent/cron-jobs`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				time: '09:00',
				frequency: 'custom',
				cronExpression: '0 9 * * *',
				model: null,
				prompt: 'Morning digest'
			})
		})
		expect(created.status).toBe(201)
		const stored = (await created.json()) as {
			id: string
			cronExpression?: string
		}
		expect(stored.id).not.toBe('')
		expect(stored.cronExpression).toBe('0 9 * * *')

		// Full-job edit by id: switching to daily drops the expression.
		const patched = await fetch(
			`${BASE}/agent/_superagent/cron-jobs/${stored.id}`,
			{
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					time: '10:30',
					frequency: 'daily',
					model: null,
					prompt: 'Morning digest'
				})
			}
		)
		expect(patched.status).toBe(200)
		const updated = (await patched.json()) as {
			time: string
			cronExpression?: string
		}
		expect(updated.time).toBe('10:30')
		expect(updated.cronExpression).toBeUndefined()

		// Guards: unknown job and unknown agent 404.
		const missingJob = await fetch(
			`${BASE}/agent/_superagent/cron-jobs/ghost`,
			{ method: 'PATCH', body: JSON.stringify({}) }
		)
		expect(missingJob.status).toBe(404)
		const missingAgent = await fetch(`${BASE}/agent/ghost/cron-jobs`)
		expect(missingAgent.status).toBe(404)

		// Delete by id is a 204; a second delete 404s.
		const removed = await fetch(
			`${BASE}/agent/_superagent/cron-jobs/${stored.id}`,
			{ method: 'DELETE' }
		)
		expect(removed.status).toBe(204)
		const again = await fetch(
			`${BASE}/agent/_superagent/cron-jobs/${stored.id}`,
			{ method: 'DELETE' }
		)
		expect(again.status).toBe(404)
	})
	it("updates the agents list entry when PATCH changes the agent's name or icon", async () => {
		const res = await fetch(`${BASE}/agent/scribe/config`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ name: 'Scribe Two', icon: 'bot' })
		})
		expect(res.status).toBe(200)

		const list = (await (await fetch(`${BASE}/agents`)).json()) as {
			agents: { id: string; name: string; label: string; icon: string }[]
		}
		const entry = list.agents.find((agent) => agent.id === 'scribe')
		expect(entry?.name).toBe('Scribe Two')
		expect(entry?.icon).toBe('bot')
	})

	it('saves the system agent configuration without touching its identity', async () => {
		const res = await fetch(`${BASE}/agent/_superagent/config`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				operatingInstructions: 'patched',
				soul: { personality: 'patched', identity: 'patched' }
			})
		})
		expect(res.status).toBe(200)
		const body = (await res.json()) as {
			name: string
			icon: string
			operatingInstructions: string
		}
		expect(body.name).toBe('Ava')
		expect(body.icon).toBe('message-square')
		expect(body.operatingInstructions).toBe('patched')
	})

	it('creates agents via POST /agent with a server-minted id', async () => {
		const created = await fetch(`${BASE}/agent`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Research Team',
				icon: 'bot',
				soul: { personality: '', identity: '' },
				userContext: 'prefers terse answers',
				operatingInstructions: '',
				toolsContext: ''
			})
		})
		expect(created.status).toBe(201)
		const { id } = (await created.json()) as { id: string }
		expect(id).toMatch(
			/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
		)

		const list = (await (await fetch(`${BASE}/agents`)).json()) as {
			agents: { id: string; name: string; label: string; icon: string }[]
		}
		const entry = list.agents.find((agent) => agent.id === id)
		expect(entry?.name).toBe('Research Team')

		const config = (await (
			await fetch(`${BASE}/agent/${id}/config`)
		).json()) as { name: string; userContext?: string }
		expect(config.name).toBe('Research Team')
		// userContext persists at creation, like the real backend.
		expect(config.userContext).toBe('prefers terse answers')
	})

	it('rejects duplicate names with 409 and no auto-suffix', async () => {
		const payload = JSON.stringify({
			name: 'Research',
			icon: 'bot',
			config: {
				soul: { personality: '', identity: '' },
				operatingInstructions: '',
				toolsContext: ''
			}
		})

		const duplicate = await fetch(`${BASE}/agent`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: payload
		})
		expect(duplicate.status).toBe(409)
		const body = (await duplicate.json()) as { message: string }
		expect(body.message).toBe('An agent named "Research" already exists')

		const caseVariant = await fetch(`${BASE}/agent`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'RESEARCH',
				icon: 'bot',
				config: {
					soul: { personality: '', identity: '' },
					operatingInstructions: '',
					toolsContext: ''
				}
			})
		})
		expect(caseVariant.status).toBe(409)
	})

	it('folds case ASCII-only: Éclair and éclair are two names', async () => {
		const post = (name: string) =>
			fetch(`${BASE}/agent`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name,
					icon: 'bot',
					soul: { personality: '', identity: '' },
					operatingInstructions: '',
					toolsContext: ''
				})
			})

		const first = await post('Éclair')
		expect(first.status).toBe(201)
		const lowerCase = await post('éclair')
		expect(lowerCase.status).toBe(201)
		const sameName = await post('ÉCLAIR')
		expect(sameName.status).toBe(409)
	})

	it('rejects blank names and accepts free-form ones', async () => {
		for (const name of ['', '   ']) {
			const res = await fetch(`${BASE}/agent`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name,
					icon: 'bot',
					soul: { personality: '', identity: '' },
					operatingInstructions: '',
					toolsContext: ''
				})
			})
			expect(res.status).toBe(400)
			const body = (await res.json()) as { message: string }
			expect(body.message).toBe('Agent name is required')
		}

		const symbols = await fetch(`${BASE}/agent`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Symbols & Spaces!',
				icon: 'bot',
				soul: { personality: '', identity: '' },
				operatingInstructions: '',
				toolsContext: ''
			})
		})
		expect(symbols.status).toBe(201)
	})

	it('answers a rename onto a taken name with 409', async () => {
		const res = await fetch(`${BASE}/agent/scribe/config`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ name: 'research' })
		})
		expect(res.status).toBe(409)
		expect(((await res.json()) as { message: string }).message).toBe(
			'An agent named "research" already exists'
		)
	})

	it('rejects control characters and over-long names', async () => {
		for (const [name, message] of [
			['A\nB', 'Name cannot contain control or invisible characters'],
			['Ava\u200B', 'Name cannot contain control or invisible characters'],
			['a'.repeat(101), 'Name is limited to 100 characters']
		] as const) {
			const res = await fetch(`${BASE}/agent`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name,
					icon: 'bot',
					soul: { personality: '', identity: '' },
					operatingInstructions: '',
					toolsContext: ''
				})
			})
			expect(res.status).toBe(400)
			expect(((await res.json()) as { message: string }).message).toBe(message)
		}
	})

	it('stores names in NFC so the other spelling is a duplicate', async () => {
		const created = await fetch(`${BASE}/agent`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Cafe\u0301',
				icon: 'bot',
				soul: { personality: '', identity: '' },
				operatingInstructions: '',
				toolsContext: ''
			})
		})
		expect(created.status).toBe(201)
		const duplicate = await fetch(`${BASE}/agent`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Caf\u00e9',
				icon: 'bot',
				soul: { personality: '', identity: '' },
				operatingInstructions: '',
				toolsContext: ''
			})
		})
		expect(duplicate.status).toBe(409)
	})

	it('treats a null name as absent on rename', async () => {
		const res = await fetch(`${BASE}/agent/scribe/config`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ name: null, operatingInstructions: 'null name' })
		})
		expect(res.status).toBe(200)
		const body = (await res.json()) as {
			name: string
			operatingInstructions: string
		}
		expect(body.name).toBe('Scribe Two')
		expect(body.operatingInstructions).toBe('null name')
	})

	describe('auth endpoints', () => {
		it('exchanges the seeded token for a session cookie', async () => {
			const res = await fetch(`${BASE}/auth/exchange`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ token: 'ava-mock-token' })
			})
			expect(res.status).toBe(200)
			expect(res.headers.get('set-cookie')).toContain('ava_session=')
			expect(res.headers.get('set-cookie')).toContain('HttpOnly')
		})

		it('rejects a wrong token with 401', async () => {
			const res = await fetch(`${BASE}/auth/exchange`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ token: 'nope' })
			})
			expect(res.status).toBe(401)
		})

		it('serves /auth/me only with a session cookie', async () => {
			const anon = await fetch(`${BASE}/auth/me`)
			expect(anon.status).toBe(401)

			const authed = await fetch(`${BASE}/auth/me`, {
				headers: { cookie: 'ava_session=mock-session' }
			})
			expect(authed.status).toBe(200)
		})

		it('expires the session cookie on logout', async () => {
			const res = await fetch(`${BASE}/auth/logout`, { method: 'POST' })
			expect(res.status).toBe(204)
			expect(res.headers.get('set-cookie')).toContain('ava_session=;')
		})
	})

	describe('provider catalog endpoints', () => {
		it('answers the merged catalog: starters keyless, custom models only', async () => {
			const body = (await (await fetch(`${BASE}/providers`)).json()) as {
				providers: Array<{
					id: string
					name: string
					hasKey: boolean
					apiKey?: string
					models: Array<{ id: string; contextWindow?: number }>
				}>
			}
			expect(body.providers.map((p) => p.name)).toEqual([
				'Anthropic',
				'Gemini',
				'Grok',
				'OpenAI'
			])
			// Rows carry custom ids only — system models live behind
			// the models endpoints.
			for (const provider of body.providers) {
				expect(provider.models).toEqual([])
				expect(provider).not.toHaveProperty('apiKey')
				expect(provider.hasKey).toBe(false)
			}

			const models = (await (await fetch(`${BASE}/models`)).json()) as {
				groups: Array<{
					providerName: string
					models: Array<{ id: string; providerId: string }>
				}>
			}
			expect(
				models.groups.find((g) => g.providerName === 'OpenAI')?.models
			).toEqual([
				{ id: 'openai/gpt-3.5-turbo', providerId: 'openai' },
				{ id: 'openai/gpt-4', providerId: 'openai' }
			])

			// The settings expand serves one starter's system model ids.
			const openai = (
				await (await fetch(`${BASE}/providers/openai/models`)).json()
			).systemModels as string[]
			expect(openai).toEqual(['openai/gpt-3.5-turbo', 'openai/gpt-4'])
		})

		it('creates providers via POST with an opaque id and validates input', async () => {
			const created = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Mistral',
					baseUrl: 'https://api.mistral.ai/v1',
					apiKey: 'sk-m'
				})
			})
			expect(created.status).toBe(201)
			const { id } = (await created.json()) as { id: string }
			// The id is server-generated and opaque — nothing derives
			// from the display name.
			expect(id).not.toBe('mistral')
			expect(id.length).toBeGreaterThan(0)

			const noName = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ name: '  ', baseUrl: 'https://x.dev' })
			})
			expect(noName.status).toBe(400)

			const badUrl = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ name: 'No URL' })
			})
			expect(badUrl.status).toBe(400)

			// The created row masks its key in GET responses.
			const listed = (await (await fetch(`${BASE}/providers`)).json()) as {
				providers: Array<{ id: string; hasKey: boolean }>
			}
			expect(listed.providers.find((p) => p.id === id)?.hasKey).toBe(true)
		})

		it('stores the provider protocol and validates it on create and patch', async () => {
			const created = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Claude',
					baseUrl: 'https://api.anthropic.com/v1',
					protocol: 'anthropic',
					apiKey: ''
				})
			})
			expect(created.status).toBe(201)
			const { id } = (await created.json()) as { id: string }

			// An explicit empty protocol takes the create default, like the API.
			const blank = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Blank',
					baseUrl: 'https://api.example/v1',
					protocol: ''
				})
			})
			expect(blank.status).toBe(201)
			const blankBody = (await blank.json()) as { id: string }
			const listed = (await (await fetch(`${BASE}/providers`)).json()) as {
				providers: Array<{ id: string; protocol: string }>
			}
			expect(listed.providers.find((p) => p.id === id)?.protocol).toBe(
				'anthropic'
			)
			expect(
				listed.providers.find((p) => p.id === blankBody.id)?.protocol
			).toBe('openai')

			const bad = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Bad',
					baseUrl: 'https://api.example/v1',
					protocol: 'other'
				})
			})
			expect(bad.status).toBe(400)

			// A protocol change rides the patch; an explicit empty one is 400.
			const switched = await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ protocol: 'openai' })
			})
			expect(switched.status).toBe(200)
			const switchedBody = (await switched.json()) as { protocol: string }
			expect(switchedBody.protocol).toBe('openai')

			const empty = await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ protocol: '  ' })
			})
			expect(empty.status).toBe(400)

			// JSON null is absent, like the API's pointer field: create takes
			// the default and a patch leaves the stored protocol alone.
			const nullCreate = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Null',
					baseUrl: 'https://api.example/v1',
					protocol: null
				})
			})
			expect(nullCreate.status).toBe(201)
			const nullBody = (await nullCreate.json()) as { id: string }
			const afterNull = (await (await fetch(`${BASE}/providers`)).json()) as {
				providers: Array<{ id: string; protocol: string }>
			}
			expect(
				afterNull.providers.find((p) => p.id === nullBody.id)?.protocol
			).toBe('openai')
			const nullPatchProvider = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Null Patch Claude',
					baseUrl: 'https://api.anthropic.com/v1',
					protocol: 'anthropic',
					apiKey: ''
				})
			})
			expect(nullPatchProvider.status).toBe(201)
			const nullPatchID = ((await nullPatchProvider.json()) as { id: string })
				.id
			const nullPatch = await fetch(`${BASE}/providers/${nullPatchID}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ protocol: null })
			})
			expect(nullPatch.status).toBe(200)
			const nullPatchBody = (await nullPatch.json()) as { protocol: string }
			expect(nullPatchBody.protocol).toBe('anthropic')

			// A non-string protocol fails JSON decode in the API: 400 Invalid
			// request body on both routes, never a handler exception.
			for (const [method, url] of [
				['POST', `${BASE}/providers`],
				['PATCH', `${BASE}/providers/${id}`]
			] as const) {
				const response = await fetch(url, {
					method,
					headers: { 'content-type': 'application/json' },
					body: JSON.stringify({
						name: 'Number',
						baseUrl: 'https://api.example/v1',
						protocol: 123
					})
				})
				expect(response.status).toBe(400)
				expect(await response.json()).toEqual({
					message: 'Invalid request body'
				})
			}

			// The API decodes the body before validating fields, so a
			// non-string protocol wins even when other fields are bad.
			for (const [method, url] of [
				['POST', `${BASE}/providers`],
				['PATCH', `${BASE}/providers/${id}`]
			] as const) {
				const response = await fetch(url, {
					method,
					headers: { 'content-type': 'application/json' },
					body: JSON.stringify({
						name: '',
						baseUrl: 'not-a-url',
						protocol: 123
					})
				})
				expect(response.status).toBe(400)
				expect(await response.json()).toEqual({
					message: 'Invalid request body'
				})
			}
		})

		it('replaces the model list on PATCH and keeps a blank apiKey', async () => {
			const created = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Mistral',
					baseUrl: 'https://api.mistral.ai/v1',
					apiKey: 'sk-m'
				})
			})
			const { id } = (await created.json()) as { id: string }

			const res = await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					models: [
						{ id: 'mistral/mistral-large' },
						{ id: 'mistral/mistral-small' }
					]
				})
			})
			expect(res.status).toBe(200)
			const provider = (await res.json()) as {
				models: Array<{ id: string; contextWindow?: number }>
				hasKey: boolean
			}
			expect(provider.models).toEqual([
				{ id: 'mistral/mistral-large' },
				{ id: 'mistral/mistral-small' }
			])
			// No apiKey in the patch: the stored key survives.
			expect(provider.hasKey).toBe(true)

			const empty = await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					models: [{ id: 'mistral/mistral-large' }, { id: '' }]
				})
			})
			expect(empty.status).toBe(400)

			const duplicate = await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					models: [
						{ id: 'mistral/mistral-large' },
						{ id: 'mistral/mistral-large' }
					]
				})
			})
			expect(duplicate.status).toBe(400)

			const missing = await fetch(`${BASE}/providers/ghost`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ name: 'Ghost' })
			})
			expect(missing.status).toBe(404)
		})

		it('refuses to claim a model id another provider owns', async () => {
			// A custom id belongs to the provider that typed it first.
			const first = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ name: 'One', baseUrl: 'https://one.dev/v1' })
			})
			const { id: one } = (await first.json()) as { id: string }
			await fetch(`${BASE}/providers/${one}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ models: [{ id: 'one/m1' }] })
			})
			const second = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ name: 'Two', baseUrl: 'https://two.dev/v1' })
			})
			const { id: two } = (await second.json()) as { id: string }
			const claim = await fetch(`${BASE}/providers/${two}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ models: [{ id: 'one/m1' }] })
			})
			expect(claim.status).toBe(409)
			expect(await claim.json()).toEqual({
				message: 'Model "one/m1" already belongs to another provider'
			})

			// The rejected replace saved nothing.
			const listed = (await (await fetch(`${BASE}/providers`)).json()) as {
				providers: Array<{
					id: string
					models: Array<{ id: string; contextWindow?: number }>
				}>
			}
			expect(listed.providers.find((p) => p.id === two)?.models).toEqual([])
		})

		it('keeps stored model strings when the model or provider goes away', async () => {
			const created = await fetch(`${BASE}/providers`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({
					name: 'Pin Target',
					baseUrl: 'https://api.mistral.ai/v1'
				})
			})
			const { id } = (await created.json()) as { id: string }
			await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ models: [{ id: 'pinned/mistral-large' }] })
			})

			// A cron job on the superagent pins pinned/mistral-large.
			const pinned = (await (
				await fetch(`${BASE}/agent/_superagent/cron-jobs`, {
					method: 'POST',
					headers: { 'content-type': 'application/json' },
					body: JSON.stringify({
						time: '09:00',
						frequency: 'daily',
						model: 'pinned/mistral-large',
						prompt: 'digest'
					})
				})
			).json()) as { id: string }

			// Dropping the model leaves the stored string verbatim —
			// staleness is caught at call time, not by a sweep.
			const clear = await fetch(`${BASE}/providers/${id}`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ models: [] })
			})
			expect(clear.status).toBe(200)
			const afterDrop = (await (
				await fetch(`${BASE}/agent/_superagent/cron-jobs`)
			).json()) as { cronJobs: Array<{ id: string; model: string }> }
			expect(
				afterDrop.cronJobs.find((job) => job.id === pinned.id)?.model
			).toBe('pinned/mistral-large')

			const deleted = await fetch(`${BASE}/providers/${id}`, {
				method: 'DELETE'
			})
			expect(deleted.status).toBe(200)
			expect(await deleted.json()).toEqual({ message: 'Provider deleted' })
			const afterDelete = (await (
				await fetch(`${BASE}/agent/_superagent/cron-jobs`)
			).json()) as { cronJobs: Array<{ id: string; model: string }> }
			expect(
				afterDelete.cronJobs.find((job) => job.id === pinned.id)?.model
			).toBe('pinned/mistral-large')
			const gone = await fetch(`${BASE}/providers/${id}`, {
				method: 'DELETE'
			})
			expect(gone.status).toBe(404)
		})
	})

	describe('agent tool endpoints', () => {
		it('answers the seeded view: inherited tools, global switch shown', async () => {
			const body = (await (
				await fetch(`${BASE}/agent/research/tools`)
			).json()) as {
				tools: Array<{
					id: string
					globalEnabled: boolean
					locallyDisabled: boolean
				}>
				servers: Array<{
					serverId: string
					name: string
					agentEnabled: boolean
					serverEnabled: boolean
					catalogState: string
				}>
			}
			// The view row carries display fields too; the switches are
			// the contract under test. Research inherited everything: the
			// built-in is globally on, the seeded MCP tools are off, and no
			// row holds an opt-out.
			expect(
				body.tools.map(({ id, globalEnabled, locallyDisabled }) => ({
					id,
					globalEnabled,
					locallyDisabled
				}))
			).toEqual([
				{
					id: 'duckduckgo_search',
					globalEnabled: true,
					locallyDisabled: false
				},
				{
					id: `${NOTES_SERVER_ID}:search_notes`,
					globalEnabled: false,
					locallyDisabled: false
				},
				{
					id: `${NOTES_SERVER_ID}:fetch_note`,
					globalEnabled: false,
					locallyDisabled: false
				},
				{
					id: `${LOCAL_NOTES_SERVER_ID}:echo`,
					globalEnabled: false,
					locallyDisabled: false
				}
			])
			// Every server is listed with its gate state (absent = off) and
			// the global blockers the editor renders.
			expect(body.servers).toEqual([
				{
					serverId: NOTES_SERVER_ID,
					name: 'Notes MCP',
					agentEnabled: false,
					serverEnabled: true,
					catalogState: 'active'
				},
				{
					serverId: GITHUB_SERVER_ID,
					name: 'GitHub',
					agentEnabled: false,
					serverEnabled: true,
					catalogState: 'active'
				},
				{
					serverId: LOCAL_NOTES_SERVER_ID,
					name: 'Local Notes',
					agentEnabled: false,
					serverEnabled: true,
					catalogState: 'active'
				}
			])

			const unknownAgent = await fetch(`${BASE}/agent/ghost/tools`)
			expect(unknownAgent.status).toBe(404)
		})

		it('writes and clears the opt-out and validates the request', async () => {
			const off = await fetch(
				`${BASE}/agent/research/tools/duckduckgo_search`,
				{
					method: 'PATCH',
					headers: { 'content-type': 'application/json' },
					body: JSON.stringify({ enabled: false })
				}
			)
			expect(off.status).toBe(200)
			// The toggle answers the full saved listing, same as GET.
			const offBody = (await off.json()) as {
				tools: Array<{ id: string; locallyDisabled: boolean }>
			}
			expect(
				offBody.tools.find((t) => t.id === 'duckduckgo_search')?.locallyDisabled
			).toBe(true)

			const listed = (await (
				await fetch(`${BASE}/agent/research/tools`)
			).json()) as { tools: Array<{ id: string; locallyDisabled: boolean }> }
			expect(listed.tools[0].locallyDisabled).toBe(true)

			const backOn = await fetch(
				`${BASE}/agent/research/tools/duckduckgo_search`,
				{
					method: 'PATCH',
					headers: { 'content-type': 'application/json' },
					body: JSON.stringify({ enabled: true })
				}
			)
			const onBody = (await backOn.json()) as {
				tools: Array<{ id: string; locallyDisabled: boolean }>
			}
			expect(
				onBody.tools.find((t) => t.id === 'duckduckgo_search')?.locallyDisabled
			).toBe(false)

			const unknownTool = await fetch(`${BASE}/agent/research/tools/nope`, {
				method: 'PATCH',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ enabled: true })
			})
			expect(unknownTool.status).toBe(404)

			const missing = await fetch(
				`${BASE}/agent/research/tools/duckduckgo_search`,
				{
					method: 'PATCH',
					headers: { 'content-type': 'application/json' },
					body: JSON.stringify({})
				}
			)
			expect(missing.status).toBe(400)
		})

		it('lets a newly created agent inherit the built-ins', async () => {
			const created = await fetch(`${BASE}/agent`, {
				method: 'POST',
				headers: { 'content-type': 'application/json' },
				body: JSON.stringify({ name: 'Toolcheck', icon: 'bot' })
			})
			const { id } = (await created.json()) as { id: string }
			const body = (await (
				await fetch(`${BASE}/agent/${id}/tools`)
			).json()) as { tools: Array<{ locallyDisabled: boolean }> }
			// No per-agent row was written: the built-in is inherited.
			expect(body.tools[0].locallyDisabled).toBe(false)
		})
	})

	describe('mock agent MCP gate', () => {
		it('flips the gate only: the agent opt-out survives every toggle', async () => {
			const listing = async () =>
				(await (await fetch(`${BASE}/agent/research/tools`)).json()) as {
					tools: Array<{ id: string; locallyDisabled: boolean }>
					servers: Array<{ serverId: string; agentEnabled: boolean }>
				}
			const gate = (enabled: boolean) =>
				fetch(`${BASE}/agent/research/mcp/${NOTES_SERVER_ID}`, {
					method: 'PATCH',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({ enabled })
				})

			const before = await listing()
			expect(
				before.servers.find((row) => row.serverId === NOTES_SERVER_ID)
					?.agentEnabled
			).toBe(false)

			// The gate opens: no per-tool row is written either way.
			const first = await gate(true)
			expect(first.status).toBe(200)
			const after = await listing()
			expect(
				after.servers.find((row) => row.serverId === NOTES_SERVER_ID)
					?.agentEnabled
			).toBe(true)
			for (const id of [
				`${NOTES_SERVER_ID}:search_notes`,
				`${NOTES_SERVER_ID}:fetch_note`
			]) {
				expect(
					after.tools.find((tool) => tool.id === id)?.locallyDisabled
				).toBe(false)
			}

			// Opt out of one tool, off -> on: the opt-out survives.
			const optOut = await fetch(
				`${BASE}/agent/research/tools/${NOTES_SERVER_ID}:fetch_note`,
				{
					method: 'PATCH',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({ enabled: false })
				}
			)
			expect(optOut.status).toBe(200)
			expect((await gate(false)).status).toBe(200)
			expect((await gate(true)).status).toBe(200)
			const preserved = await listing()
			expect(
				preserved.tools.find(
					(tool) => tool.id === `${NOTES_SERVER_ID}:fetch_note`
				)?.locallyDisabled
			).toBe(true)
			expect(
				preserved.tools.find(
					(tool) => tool.id === `${NOTES_SERVER_ID}:search_notes`
				)?.locallyDisabled
			).toBe(false)
		})

		it('rejects an unknown server and a missing switch', async () => {
			const unknown = await fetch(`${BASE}/agent/research/mcp/ghost`, {
				method: 'PATCH',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ enabled: true })
			})
			expect(unknown.status).toBe(404)

			const missing = await fetch(
				`${BASE}/agent/research/mcp/${NOTES_SERVER_ID}`,
				{
					method: 'PATCH',
					headers: { 'Content-Type': 'application/json' },
					body: JSON.stringify({})
				}
			)
			expect(missing.status).toBe(400)
		})
	})
})

// The mock mirrors the backend's policy rules so the UI exercises them
// without a server.
describe('mock API MCP policy', () => {
	// The sidebar listing carries only entry identity and the switch;
	// stored definitions stay on the per-tool endpoint.
	it('answers the lean installed listing without page data', async () => {
		const body = (await (await fetch(`${BASE}/plugins/installed`)).json()) as {
			servers: Record<string, unknown>[]
			builtinTools: Record<string, unknown>[]
		}
		expect(body.builtinTools.length).toBeGreaterThan(0)
		const allowed = ['id', 'name', 'enabled']
		for (const row of [...body.servers, ...body.builtinTools]) {
			for (const key of Object.keys(row)) {
				expect(allowed.includes(key), `unexpected key ${key}`).toBe(true)
			}
		}

		const id = String(body.builtinTools[0].id)
		const tool = (await (await fetch(`${BASE}/tools/${id}`)).json()) as Record<
			string,
			unknown
		>
		expect(tool).not.toHaveProperty('definitionJson')
		expect(tool).toHaveProperty('enabled')
	})

	it('answers a server with its stored instructions, without the key when it has none', async () => {
		const read = async (id: string) =>
			(
				(await (await fetch(`${BASE}/mcp/servers/${id}`)).json()) as {
					server: Record<string, unknown>
				}
			).server

		expect((await read(NOTES_SERVER_ID)).instructions).toBe(
			NOTES_SERVER_INSTRUCTIONS
		)
		expect(await read(GITHUB_SERVER_ID)).not.toHaveProperty('instructions')
	})

	it('masks userinfo in every rendered endpoint, like the backend', async () => {
		const created = await fetch(`${BASE}/mcp/servers`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Userinfo Test',
				url: 'http://u:secret-pass@127.0.0.1:3333/mcp',
				allowPrivateNetwork: true,
				allowPlaintext: true
			})
		})
		expect(created.status).toBe(201)
		const { server: row } = (await created.json()) as {
			server: { id: string; url: string }
		}
		expect(row.url).toContain('%5Bredacted%5D')
		expect(row.url).not.toContain('secret-pass')

		const read = (await (
			await fetch(`${BASE}/mcp/servers/${row.id}`)
		).json()) as {
			server: { id: string; url?: string }
		}
		const view = read.server.url ?? ''
		expect(view).toContain('%5Bredacted%5D')
		expect(view).not.toContain('secret-pass')

		// The definition endpoint rides the same helper; its no-userinfo
		// pass-through is pinned by the stored-definition test below.
	})

	it('clears the destination approvals when the URL changes', async () => {
		const created = await fetch(`${BASE}/mcp/servers`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Approval Test',
				url: 'http://127.0.0.1:3333/mcp',
				allowPrivateNetwork: true,
				allowPlaintext: true
			})
		})
		expect(created.status).toBe(201)
		const { server: row } = (await created.json()) as {
			server: {
				id: string
				allowPrivateNetwork: boolean
				allowPlaintext: boolean
			}
		}
		expect(row.allowPrivateNetwork).toBe(true)

		const patched = await fetch(`${BASE}/mcp/servers/${row.id}`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ url: 'https://mcp.example.com/mcp' })
		})
		expect(patched.status).toBe(200)
		const after = (await patched.json()) as {
			server: { allowPrivateNetwork: boolean; allowPlaintext: boolean }
		}
		expect(after.server.allowPrivateNetwork).toBe(false)
		expect(after.server.allowPlaintext).toBe(false)
	})

	// Validate-then-mutate: a patch that fails validation must not
	// flip the switch — the 400 answers before any row state changes.
	it('leaves enabled untouched when a patch fails validation', async () => {
		const created = await fetch(`${BASE}/mcp/servers`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Validate Flip',
				url: 'http://127.0.0.1:3333/mcp'
			})
		})
		expect(created.status).toBe(201)
		const { server: row } = (await created.json()) as {
			server: { id: string }
		}

		const rejected = await fetch(`${BASE}/mcp/servers/${row.id}`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ enabled: false, name: '🚀' })
		})
		expect(rejected.status).toBe(400)

		const read = (await (
			await fetch(`${BASE}/mcp/servers/${row.id}`)
		).json()) as {
			server: { id: string; enabled: boolean }
		}
		expect(read.server.enabled).toBe(true)
	})

	it('answers an MCP rename onto a taken prefix with 409', async () => {
		const res = await fetch(`${BASE}/mcp/servers/${GITHUB_SERVER_ID}`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ name: 'notes mcp' })
		})
		expect(res.status).toBe(409)
		expect(((await res.json()) as { message: string }).message).toBe(
			'Another server already uses the tool prefix "notes_mcp". Change the name.'
		)
		const read = (await (
			await fetch(`${BASE}/mcp/servers/${GITHUB_SERVER_ID}`)
		).json()) as {
			server: { name: string }
		}
		expect(read.server.name).toBe('GitHub')
	})

	it('answers validation before the prefix conflict', async () => {
		const res = await fetch(`${BASE}/mcp/servers/${GITHUB_SERVER_ID}`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ name: 'notes mcp', timeoutMs: 0 })
		})
		expect(res.status).toBe(400)
		expect(((await res.json()) as { message: string }).message).toBe(
			'timeoutMs must be between 1 and 600000'
		)
	})

	it('reaches a gated agent on a global enable, except where it opted out', async () => {
		// scribe uses the notes server and explicitly disabled fetch_note.
		await fetch(`${BASE}/tools/${NOTES_SERVER_ID}:fetch_note`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ enabled: true })
		})
		await fetch(`${BASE}/tools/${NOTES_SERVER_ID}:search_notes`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ enabled: true })
		})
		const body = (await (await fetch(`${BASE}/agent/scribe/tools`)).json()) as {
			tools: Array<{
				id: string
				globalEnabled: boolean
				locallyDisabled: boolean
			}>
		}
		expect(
			body.tools.find((tool) => tool.id === `${NOTES_SERVER_ID}:search_notes`)
		).toMatchObject({ globalEnabled: true, locallyDisabled: false })
		expect(
			body.tools.find((tool) => tool.id === `${NOTES_SERVER_ID}:fetch_note`)
		).toMatchObject({ globalEnabled: true, locallyDisabled: true })
	})

	it('serves the stored definition and nothing else', async () => {
		const res = await fetch(
			`${BASE}/mcp/servers/${NOTES_SERVER_ID}/tools/${NOTES_SERVER_ID}:search_notes/definition`
		)
		expect(res.status).toBe(200)
		const body = (await res.json()) as Record<string, unknown>
		// Connection facts live in the server config, not here.
		expect(Object.keys(body)).toEqual(['definitionJson'])
		expect(JSON.parse(String(body.definitionJson)).name).toBe('search_notes')

		const missing = await fetch(
			`${BASE}/mcp/servers/${NOTES_SERVER_ID}/tools/duckduckgo_search/definition`
		)
		expect(missing.status).toBe(404)
	})

	it("answers the definition's 404s in the backend's order", async () => {
		const noServer = await fetch(
			`${BASE}/mcp/servers/ghost/tools/${NOTES_SERVER_ID}:search_notes/definition`
		)
		expect(noServer.status).toBe(404)
		expect(((await noServer.json()) as { message: string }).message).toBe(
			'MCP server "ghost" not found'
		)

		const noTool = await fetch(
			`${BASE}/mcp/servers/${NOTES_SERVER_ID}/tools/ghost:tool/definition`
		)
		expect(noTool.status).toBe(404)
		expect(((await noTool.json()) as { message: string }).message).toBe(
			'Tool "ghost:tool" not found'
		)

		const wrongOwner = await fetch(
			`${BASE}/mcp/servers/${NOTES_SERVER_ID}/tools/duckduckgo_search/definition`
		)
		expect(wrongOwner.status).toBe(404)
		expect(((await wrongOwner.json()) as { message: string }).message).toBe(
			`Tool "duckduckgo_search" not found on server "${NOTES_SERVER_ID}"`
		)
	})
})

describe('mock subagent endpoints', () => {
	it('lists the seeded subagent and serves its configuration', async () => {
		const list = (await (await fetch(`${BASE}/subagents`)).json()) as {
			subagents: { id: string; name: string; icon: string }[]
		}
		expect(list.subagents).toContainEqual({
			id: 'librarian',
			name: 'Librarian',
			icon: 'globe'
		})

		const detail = (await (
			await fetch(`${BASE}/subagent/librarian/config`)
		).json()) as Record<string, unknown>
		expect(detail).toMatchObject({
			id: 'librarian',
			name: 'Librarian',
			icon: 'globe',
			callingAgentDescription: expect.any(String),
			operatingInstructions: expect.any(String),
			toolsContext: '',
			model: null
		})
		expect(detail.soul).toEqual({
			personality: expect.any(String),
			identity: expect.any(String)
		})
		// Subagents carry no agent-only fields.
		expect(detail).not.toHaveProperty('heartbeat')
		expect(detail).not.toHaveProperty('cronJobs')
		expect(detail).not.toHaveProperty('userContext')
	})

	it('creates a subagent, rejects bad names and duplicates', async () => {
		const created = await fetch(`${BASE}/subagent`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({
				name: 'Archivist',
				icon: 'pencil',
				callingAgentDescription: 'Files everything and finds it later',
				soul: { personality: 'Tidy', identity: 'Keeper' },
				operatingInstructions: 'File everything',
				toolsContext: ''
			})
		})
		expect(created.status).toBe(201)
		const createdBody = (await created.json()) as { id: string }
		expect(createdBody.id).toMatch(
			/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
		)
		createdSubagentId = createdBody.id

		const missingDescription = await fetch(`${BASE}/subagent`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ name: 'Archivist' })
		})
		expect(missingDescription.status).toBe(400)
		expect(await missingDescription.json()).toMatchObject({
			message: 'Calling agent description is required'
		})

		const invalid = await fetch(`${BASE}/subagent`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ name: '   ' })
		})
		expect(invalid.status).toBe(400)
		expect(((await invalid.json()) as { message: string }).message).toBe(
			'Subagent name is required'
		)

		const wrongDescriptionType = await fetch(`${BASE}/subagent`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({
				name: 'Typed Archivist',
				callingAgentDescription: 42
			})
		})
		expect(wrongDescriptionType.status).toBe(400)
		expect(await wrongDescriptionType.json()).toMatchObject({
			message: 'Invalid request body'
		})

		const duplicate = await fetch(`${BASE}/subagent`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({
				name: 'Archivist',
				callingAgentDescription: 'Files everything and finds it later'
			})
		})
		expect(duplicate.status).toBe(409)
		expect(((await duplicate.json()) as { message: string }).message).toBe(
			'A subagent named "Archivist" already exists'
		)
	})

	it('patches only the fields a subagent patch carries', async () => {
		const patched = await fetch(
			`${BASE}/subagent/${createdSubagentId}/config`,
			{
				method: 'PATCH',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ operatingInstructions: 'Cite every claim' })
			}
		)
		expect(patched.status).toBe(200)
		expect(await patched.json()).toMatchObject({
			id: createdSubagentId,
			name: 'Archivist',
			icon: 'pencil',
			callingAgentDescription: 'Files everything and finds it later',
			model: null,
			soul: { personality: 'Tidy', identity: 'Keeper' },
			operatingInstructions: 'Cite every claim',
			toolsContext: ''
		})

		// A null description is omitted, matching the Go pointer-field
		// decoder; it neither crashes nor clears the stored value.
		const nullDescription = await fetch(
			`${BASE}/subagent/${createdSubagentId}/config`,
			{
				method: 'PATCH',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ callingAgentDescription: null })
			}
		)
		expect(nullDescription.status).toBe(200)
		expect(await nullDescription.json()).toMatchObject({
			callingAgentDescription: 'Files everything and finds it later'
		})

		// Model rides the same patch: a selection stores, null clears.
		const selected = await fetch(
			`${BASE}/subagent/${createdSubagentId}/config`,
			{
				method: 'PATCH',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({
					model: { id: 'gpt-4', providerId: 'anthropic' }
				})
			}
		)
		expect(selected.status).toBe(200)
		expect(await selected.json()).toMatchObject({
			model: { id: 'gpt-4', providerId: 'anthropic' }
		})

		const cleared = await fetch(
			`${BASE}/subagent/${createdSubagentId}/config`,
			{
				method: 'PATCH',
				headers: { 'Content-Type': 'application/json' },
				body: JSON.stringify({ model: null })
			}
		)
		expect(cleared.status).toBe(200)
		expect(await cleared.json()).toMatchObject({ model: null })

		const missing = await fetch(`${BASE}/subagent/ghost/config`, {
			method: 'PATCH',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ name: 'Ghost' })
		})
		expect(missing.status).toBe(404)
		expect(((await missing.json()) as { message: string }).message).toBe(
			'Subagent "ghost" not found'
		)
	})

	it('answers a subagent rename onto a taken name with 409', async () => {
		const res = await fetch(`${BASE}/subagent/${createdSubagentId}/config`, {
			method: 'PATCH',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ name: 'LIBRARIAN' })
		})
		expect(res.status).toBe(409)
		expect(((await res.json()) as { message: string }).message).toBe(
			'A subagent named "LIBRARIAN" already exists'
		)
	})

	it('rejects an over-long subagent rename', async () => {
		const res = await fetch(`${BASE}/subagent/${createdSubagentId}/config`, {
			method: 'PATCH',
			headers: { 'Content-Type': 'application/json' },
			body: JSON.stringify({ name: 'a'.repeat(101) })
		})
		expect(res.status).toBe(400)
		expect(((await res.json()) as { message: string }).message).toBe(
			'Name is limited to 100 characters'
		)
	})

	it('deletes a subagent and 404s on unknown ids', async () => {
		const removed = await fetch(`${BASE}/subagent/${createdSubagentId}`, {
			method: 'DELETE'
		})
		expect(removed.status).toBe(204)

		expect(
			(await fetch(`${BASE}/subagent/${createdSubagentId}/config`)).status
		).toBe(404)

		const unknown = await fetch(`${BASE}/subagent/ghost`, {
			method: 'DELETE'
		})
		expect(unknown.status).toBe(404)
		expect(((await unknown.json()) as { message: string }).message).toBe(
			'Subagent "ghost" not found'
		)
	})

	it('answers malformed bodies with the backend 400s, before existence', async () => {
		// The backend decodes first: a doubly-invalid request (unknown
		// id + malformed JSON) is a 400, never a 404 or a mock 500.
		const config = await fetch(`${BASE}/subagent/librarian/config`, {
			method: 'PATCH',
			headers: { 'Content-Type': 'application/json' },
			body: 'not json'
		})
		expect(config.status).toBe(400)
		expect(((await config.json()) as { message: string }).message).toBe(
			'Invalid request body'
		)

		const membership = await fetch(`${BASE}/agent/ghost/subagents/librarian`, {
			method: 'PATCH',
			headers: { 'Content-Type': 'application/json' },
			body: 'not json'
		})
		expect(membership.status).toBe(400)
		expect(((await membership.json()) as { message: string }).message).toBe(
			'Invalid request body'
		)

		const created = await fetch(`${BASE}/subagent`, {
			method: 'POST',
			headers: { 'Content-Type': 'application/json' },
			body: 'not json'
		})
		expect(created.status).toBe(400)
		expect(((await created.json()) as { message: string }).message).toBe(
			'Invalid request body'
		)
	})
})

// The backend decodes the body before it looks anything up. Where its
// handler checks a field first, the mock keeps that order too. The
// field-order table at the end targets unknown ids, so a mock that
// checked existence first would answer 404.
describe('mock request validation order', () => {
	// Every mock route that takes a body.
	const BODY_ROUTES: [string, string][] = [
		['POST', '/auth/exchange'],
		['POST', '/agent'],
		['POST', '/agent/ghost/cron-jobs'],
		['POST', '/mcp/servers'],
		['POST', '/providers'],
		['POST', '/subagent'],
		['PATCH', '/agent/ghost/config'],
		['PATCH', '/agent/ghost/cron-jobs/ghost'],
		['PATCH', '/agent/ghost/heartbeat'],
		['PATCH', '/agent/ghost/mcp/ghost'],
		['PATCH', '/agent/ghost/subagents/ghost'],
		['PATCH', '/agent/ghost/tools/ghost'],
		['PATCH', '/mcp/servers/ghost'],
		['PATCH', '/providers/ghost'],
		['PATCH', '/subagent/ghost/config'],
		['PATCH', '/tools/ghost']
	]

	it.each(BODY_ROUTES)('%s %s: malformed body', async (method, path) => {
		const res = await send(method, path, 'not json')
		expect(res.status).toBe(400)
		expect(await res.json()).toEqual({ message: 'Invalid request body' })
	})

	// JSON that is not an object is not the shape the backend decodes
	// into, so it is a malformed body there too.
	it.each(BODY_ROUTES)(
		'%s %s: body that is not an object',
		async (method, path) => {
			for (const body of ['"x"', '5', 'true', '[]']) {
				const res = await send(method, path, body)
				expect(res.status, body).toBe(400)
				expect(await res.json(), body).toEqual({
					message: 'Invalid request body'
				})
			}
		}
	)

	// A null body leaves the backend's struct empty, so it reads as `{}`
	// here. [method, path, status, message]: both are the backend's
	// answer.
	it.each<[string, string, number, string]>([
		['POST', '/auth/exchange', 401, 'Invalid token'],
		['POST', '/agent', 400, 'Agent name is required'],
		['POST', '/agent/ghost/cron-jobs', 404, 'Agent "ghost" not found'],
		['POST', '/mcp/servers', 400, 'Server name is required'],
		['POST', '/providers', 400, 'Provider name is required'],
		['POST', '/subagent', 400, 'Subagent name is required'],
		['PATCH', '/agent/ghost/config', 404, 'Agent "ghost" not found'],
		[
			'PATCH',
			'/agent/ghost/cron-jobs/ghost',
			404,
			'Cron job "ghost" not found'
		],
		['PATCH', '/agent/ghost/heartbeat', 404, 'Agent "ghost" not found'],
		['PATCH', '/agent/ghost/mcp/ghost', 400, 'enabled is required'],
		['PATCH', '/agent/ghost/subagents/ghost', 400, 'enabled is required'],
		['PATCH', '/agent/ghost/tools/ghost', 400, 'enabled is required'],
		['PATCH', '/mcp/servers/ghost', 404, 'MCP server "ghost" not found'],
		['PATCH', '/providers/ghost', 404, 'Provider "ghost" not found'],
		['PATCH', '/subagent/ghost/config', 404, 'Subagent "ghost" not found'],
		['PATCH', '/tools/ghost', 400, 'enabled is required']
	])(
		'%s %s with a null body answers %d',
		async (method, path, status, message) => {
			const res = await send(method, path, 'null')
			expect(res.status).toBe(status)
			expect(await res.json()).toEqual({ message })
		}
	)

	// [method, path, body, status]: the field rule runs before the
	// lookup in the first four rows and after it in the last two.
	it.each<[string, string, string, number]>([
		['PATCH', '/agent/ghost/mcp/ghost', '{}', 400],
		['PATCH', '/agent/ghost/tools/ghost', '{}', 400],
		['PATCH', '/tools/ghost', '{}', 400],
		['PATCH', '/providers/ghost', '{"name":""}', 400],
		['PATCH', '/agent/ghost/config', '{"name":""}', 404],
		['PATCH', '/mcp/servers/ghost', '{"name":"!"}', 404]
	])('%s %s with %s answers %d', async (method, path, body, status) => {
		const res = await send(method, path, body)
		expect(res.status).toBe(status)
	})
})

// Answers the backend gives that a mock written from memory would get
// wrong. Each expectation was read off a server built from this tree.
describe('mock parity with the backend', () => {
	it.each<[string, string]>([
		['PATCH', '/tools/ghost'],
		['PATCH', '/agent/ghost/mcp/ghost'],
		['PATCH', '/agent/ghost/tools/ghost'],
		['PATCH', '/agent/ghost/subagents/ghost']
	])('%s %s: enabled of the wrong type, then null', async (method, path) => {
		// The backend decodes into *bool: the wrong type is a malformed
		// body, null is an absent field.
		for (const body of ['{"enabled":"yes"}', '{"enabled":1}']) {
			const res = await send(method, path, body)
			expect(res.status, body).toBe(400)
			expect(await res.json(), body).toEqual({
				message: 'Invalid request body'
			})
		}
		const absent = await send(method, path, '{"enabled":null}')
		expect(absent.status).toBe(400)
		expect(await absent.json()).toEqual({ message: 'enabled is required' })
	})

	it('answers the timeout rule before the transport rule on MCP create', async () => {
		const res = await send(
			'POST',
			'/mcp/servers',
			'{"name":"Timeout Server","timeoutMs":0}'
		)
		expect(res.status).toBe(400)
		expect(await res.json()).toEqual({
			message: 'timeoutMs must be between 1 and 600000'
		})
	})

	// Go's TrimSpace cuts U+0085 and keeps U+FEFF; JS trim() does the
	// reverse. The kept BOM then fails the name rule.
	it('trims names the way the backend does', async () => {
		const bom = await send('POST', '/agent', '{"name":"Ava\\ufeff"}')
		expect(bom.status).toBe(400)
		expect(await bom.json()).toEqual({
			message: 'Name cannot contain control or invisible characters'
		})
		const nel = await send('POST', '/agent', '{"name":"Ava\\u0085"}')
		expect(nel.status).toBe(409)
		expect(await nel.json()).toEqual({
			message: 'An agent named "Ava" already exists'
		})
		const subagent = await send(
			'POST',
			'/subagent',
			'{"name":"Librarian\\u0085","callingAgentDescription":"Finds sources"}'
		)
		expect(subagent.status).toBe(409)
		expect(await subagent.json()).toEqual({
			message: 'A subagent named "Librarian" already exists'
		})
	})

	// Every field of these two patches is a pointer in Go, so a null
	// field is an absent one and nothing stored changes.
	it.each(['/agent/research/config', '/subagent/librarian/config'])(
		'treats every null field as absent on PATCH %s',
		async (path) => {
			const before = await (await fetch(`${BASE}${path}`)).json()
			const res = await send(
				'PATCH',
				path,
				'{"icon":null,"soul":null,"operatingInstructions":null,"toolsContext":null}'
			)
			expect(res.status).toBe(200)
			expect(await res.json()).toEqual(before)
		}
	)

	it('keeps the four heartbeat fields and drops the rest', async () => {
		const saved = await send(
			'PATCH',
			'/agent/research/heartbeat',
			'{"enabled":true,"duration":"30m","content":"x","extra":"echoed"}'
		)
		expect(saved.status).toBe(200)
		// The backend sends "model": null where there is none; the mock
		// leaves the key out, which reads the same to the client.
		expect(((await saved.json()) as { heartbeat: unknown }).heartbeat).toEqual({
			enabled: true,
			duration: '30m',
			content: 'x'
		})
		expect(store.heartbeats.get('research')).toEqual({
			enabled: true,
			duration: '30m',
			content: 'x'
		})
		const empty = await send('PATCH', '/agent/research/heartbeat', '{}')
		expect(((await empty.json()) as { heartbeat: unknown }).heartbeat).toEqual({
			enabled: false,
			duration: '',
			content: ''
		})
	})

	it('refuses half a model pair with 400, like entryToDB', async () => {
		const saved = await send(
			'PATCH',
			'/agent/research/heartbeat',
			'{"model":{"id":"m1"}}'
		)
		expect(saved.status).toBe(400)
		expect(await saved.json()).toEqual({
			message: 'model needs both id and providerId'
		})
	})

	it('answers 404 for a template name that is only inherited', async () => {
		const res = await fetch(`${BASE}/catalog/install?name=__proto__`)
		expect(res.status).toBe(404)
		expect(await res.json()).toEqual({
			message: 'Server not found in registry'
		})
	})

	it('answers the backend 400 past the body cap', async () => {
		// The backend's handlers read under 1 MiB: one byte more is a
		// malformed body, and exactly the cap is read.
		const head = '{"enabled":true,"pad":"'
		const over = await send(
			'PATCH',
			'/tools/ghost',
			`${head}${'x'.repeat((1 << 20) + 1 - head.length - 2)}"}`
		)
		expect(over.status).toBe(400)
		expect(await over.json()).toEqual({ message: 'Invalid request body' })
		const atCap = await send(
			'PATCH',
			'/tools/ghost',
			`${head}${'x'.repeat((1 << 20) - head.length - 2)}"}`
		)
		expect(atCap.status).toBe(404)
		// The login exchange reads under a sixteenth of that.
		const login = await send(
			'POST',
			'/auth/exchange',
			`{"token":"${'x'.repeat(64 << 10)}"}`
		)
		expect(login.status).toBe(400)
		expect(await login.json()).toEqual({ message: 'Invalid request body' })
	})

	it('rejects an unknown transport on MCP create like the update route', async () => {
		// The backend defaults an absent or empty transport to http and
		// answers 400 for a value it does not know.
		const res = await send(
			'POST',
			'/mcp/servers',
			'{"name":"Grpc Server","transport":"grpc","url":"https://e.example/mcp"}'
		)
		expect(res.status).toBe(400)
		expect(await res.json()).toEqual({
			message: 'unsupported transport "grpc"'
		})
		const absent = await send(
			'POST',
			'/mcp/servers',
			'{"name":"Defaulted Server","url":"https://e.example/mcp"}'
		)
		expect(absent.status).toBe(201)
	})

	it('treats a null timeoutMs as absent, like the backend pointer', async () => {
		const res = await send(
			'POST',
			'/mcp/servers',
			'{"name":"Null Timeout","timeoutMs":null,"url":"https://e.example/mcp"}'
		)
		expect(res.status).toBe(201)
	})
})

describe('mock vault endpoint', () => {
	it('validates like the backend and keeps the saved secret', async () => {
		const malformed = await send('PUT', '/vault/github', 'not json')
		expect(malformed.status).toBe(400)
		expect(await malformed.json()).toEqual({
			message: 'Invalid request body'
		})

		const noKind = await send('PUT', '/vault/github', '{"value":"v"}')
		expect(noKind.status).toBe(400)
		expect(await noKind.json()).toEqual({ message: 'Secret kind is required' })

		const noValue = await send('PUT', '/vault/github', '{"kind":"api_key"}')
		expect(noValue.status).toBe(400)
		expect(await noValue.json()).toEqual({
			message: 'Secret value is required'
		})

		const saved = await send(
			'PUT',
			'/vault/github',
			'{"kind":"api_key","value":"v","meta":{"note":"probe"}}'
		)
		expect(saved.status).toBe(200)
		expect(await saved.json()).toEqual({ message: 'Secret saved' })
		expect(store.vault.get('github')).toEqual({
			kind: 'api_key',
			value: 'v',
			meta: { note: 'probe' }
		})
	})
})

// The catalog detail endpoint and the installation snapshot share one
// source of truth: the detail the mock answers is the snapshot a
// catalog-origin install stores, and a connection-target edit clears it.
describe('catalog detail and installation snapshot', () => {
	const detailUrl = (name: string) =>
		`${BASE}/catalog/server?name=${encodeURIComponent(name)}`

	it('answers one entry’s detail with the published version', async () => {
		const res = await fetch(detailUrl('io.upstash/context7'))
		expect(res.status).toBe(200)
		const detail = (await res.json()) as {
			name: string
			version: string
			transports: string[]
		}
		expect(detail.name).toBe('io.upstash/context7')
		expect(detail.version).toBe('2.1.0')
		expect(detail.transports).toEqual(['http'])
	})

	it('separates a missing entry from a missing name', async () => {
		expect((await fetch(detailUrl('io.github/missing'))).status).toBe(404)
		expect((await fetch(`${BASE}/catalog/server`)).status).toBe(400)
	})

	it('keeps a catalog snapshot across local edits and clears it on a target move', async () => {
		const created = await fetch(`${BASE}/mcp/servers`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Snapshot Test',
				url: 'https://snapshot.example/mcp',
				catalogName: 'io.upstash/context7'
			})
		})
		expect(created.status).toBe(201)
		const body = (await created.json()) as {
			server: { id: string; catalog?: { version: string } }
		}
		expect(body.server.catalog?.version).toBe('2.1.0')

		const renamed = await fetch(`${BASE}/mcp/servers/${body.server.id}`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ name: 'Snapshot Renamed' })
		})
		const renamedBody = (await renamed.json()) as {
			server: { name: string; catalog?: { version: string } }
		}
		expect(renamedBody.server.name).toBe('Snapshot Renamed')
		expect(renamedBody.server.catalog?.version).toBe('2.1.0')

		const moved = await fetch(`${BASE}/mcp/servers/${body.server.id}`, {
			method: 'PATCH',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ url: 'https://other.example/mcp' })
		})
		expect(moved.status).toBe(200)
		const movedBody = (await moved.json()) as {
			server: { catalog?: unknown }
		}
		expect(movedBody.server.catalog).toBeUndefined()
	})

	it('rejects an install naming an entry the catalog no longer has', async () => {
		const res = await fetch(`${BASE}/mcp/servers`, {
			method: 'POST',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({
				name: 'Orphan',
				url: 'https://orphan.example/mcp',
				catalogName: 'io.github/missing'
			})
		})
		expect(res.status).toBe(400)
	})
})

describe('mock OAuth prepare', () => {
	const prepare = (body: unknown) =>
		send('POST', '/mcp/oauth/prepare', JSON.stringify(body))

	it('answers no display name for a catalog target', async () => {
		const res = await prepare({
			catalogName: 'io.github/github-mcp-server',
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(409)
		const body = (await res.json()) as { name?: string }
		expect(body).not.toHaveProperty('name')
	})

	it('signs a draft in with a blank Authorization line dropped', async () => {
		const res = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				headers: { Authorization: '' }
			},
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(200)
		const body = (await res.json()) as { authorizeUrl?: string }
		expect(body.authorizeUrl).toBeTruthy()
		expect(body).not.toHaveProperty('name')
	})

	it('refuses a filled Authorization header', async () => {
		const res = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				headers: { Authorization: 'Bearer x' }
			},
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(400)
		expect(((await res.json()) as { message: string }).message).toContain(
			'The sign-in manages the Authorization header'
		)
	})

	it('refuses a stdio draft', async () => {
		const res = await prepare({
			request: {
				name: 'Draft Helper',
				transport: 'stdio',
				command: 'echo',
				acknowledgeProcessExecution: true
			},
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(400)
		expect(((await res.json()) as { message: string }).message).toBe(
			'Only HTTP servers support sign-in'
		)
	})

	it('answers the one conflict body for a taken draft prefix', async () => {
		const res = await prepare({
			request: { name: 'GitHub', url: 'https://draft.example/mcp' },
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(409)
		expect(((await res.json()) as { message: string }).message).toBe(
			'Another server already uses the tool prefix "GitHub". Change the name.'
		)
	})

	it('counts exactly one of the three targets', async () => {
		const res = await prepare({
			catalogName: 'io.github/github-mcp-server',
			request: { name: 'Draft Helper', url: 'https://draft.example/mcp' },
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(400)
		expect(((await res.json()) as { message: string }).message).toBe(
			'Provide exactly one of catalogName, serverId or request'
		)
	})

	it('treats an empty draft transport as http', async () => {
		const res = await prepare({
			request: {
				name: 'Draft Helper',
				transport: '',
				url: 'https://draft.example/mcp'
			},
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(200)
		expect(await res.json()).toMatchObject({
			authorizeUrl: expect.any(String)
		})
	})

	it('treats a null draft transport as http', async () => {
		const res = await prepare({
			request: {
				name: 'Draft Helper',
				transport: null,
				url: 'https://draft.example/mcp'
			},
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(200)
		expect(await res.json()).toMatchObject({
			authorizeUrl: expect.any(String)
		})
	})

	it('drops a null Authorization value and refuses non-string header values', async () => {
		const blank = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				headers: { Authorization: null }
			},
			returnTo: '/plugins/catalog'
		})
		expect(blank.status).toBe(200)
		expect(await blank.json()).toMatchObject({
			authorizeUrl: expect.any(String)
		})

		const bad = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				headers: { 'X-Key': 5 }
			},
			returnTo: '/plugins/catalog'
		})
		expect(bad.status).toBe(400)
		expect(await bad.json()).toEqual({ message: 'Invalid request body' })
	})

	it('trims, bounds and resolves a draft catalogName', async () => {
		const trimmed = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				catalogName: ' io.github/github-mcp-server '
			},
			returnTo: '/plugins/catalog'
		})
		expect(trimmed.status).toBe(200)
		expect(await trimmed.json()).toMatchObject({
			authorizeUrl: expect.any(String)
		})

		const long = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				catalogName: 'x'.repeat(257)
			},
			returnTo: '/plugins/catalog'
		})
		expect(long.status).toBe(400)
		expect(await long.json()).toEqual({ message: 'Catalog name too long' })

		const missing = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				catalogName: 'io.github.missing/entry'
			},
			returnTo: '/plugins/catalog'
		})
		expect(missing.status).toBe(400)
		expect(await missing.json()).toEqual({
			message: 'That plugin is no longer available in the catalog'
		})
	})

	it('refuses any filled Authorization header across letter cases', async () => {
		const res = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				headers: { Authorization: '', authorization: 'Bearer x' }
			},
			returnTo: '/plugins/catalog'
		})
		expect(res.status).toBe(400)
		expect(await res.json()).toMatchObject({
			message: expect.stringContaining(
				'The sign-in manages the Authorization header'
			)
		})
	})

	it('applies create timeout and URL validation to a draft', async () => {
		const timeout = await prepare({
			request: {
				name: 'Draft Helper',
				url: 'https://draft.example/mcp',
				timeoutMs: 0
			},
			returnTo: '/plugins/catalog'
		})
		expect(timeout.status).toBe(400)
		expect(await timeout.json()).toEqual({
			message: 'timeoutMs must be between 1 and 600000'
		})

		const url = await prepare({
			request: { name: 'Draft Helper', url: 'ftp://draft.example/mcp' },
			returnTo: '/plugins/catalog'
		})
		expect(url.status).toBe(400)
		expect(await url.json()).toMatchObject({
			message: expect.stringContaining('url must be an http(s) URL')
		})
	})
})

describe('mock skipped tools', () => {
	it('answers skippedToolCount on every server, and skippedTools only when a row has them', async () => {
		const notes = (await (
			await fetch(`${BASE}/mcp/servers/${NOTES_SERVER_ID}`)
		).json()) as {
			server: { skippedToolCount: number; skippedTools?: { name: string }[] }
		}
		expect(notes.server.skippedToolCount).toBe(1)
		expect(notes.server.skippedTools?.map((tool) => tool.name)).toEqual([
			'deep_tool'
		])

		const github = (await (
			await fetch(`${BASE}/mcp/servers/${GITHUB_SERVER_ID}`)
		).json()) as {
			server: Record<string, unknown>
		}
		expect(github.server.skippedToolCount).toBe(0)
		expect('skippedTools' in github.server).toBe(false)
	})

	it('reports one skipped tool for the "skipped" URL on create and on refresh', async () => {
		const created = await send(
			'POST',
			'/mcp/servers',
			JSON.stringify({
				name: 'Skip Helper',
				url: 'http://127.0.0.1:3333/skipped',
				allowPrivateNetwork: true,
				allowPlaintext: true
			})
		)
		expect(created.status).toBe(201)
		const { server, tools } = (await created.json()) as {
			server: {
				id: string
				skippedToolCount: number
				skippedTools: { position: number; name: string; message: string }[]
			}
			tools: { name: string }[]
		}
		expect(server.skippedToolCount).toBe(1)
		expect(server.skippedTools).toEqual([
			{
				position: 2,
				name: 'deep_tool',
				message: 'input schema nests deeper than 32 levels'
			}
		])
		expect(tools.map((tool) => tool.name)).toEqual(['echo'])

		const refreshed = await send(
			'POST',
			`/mcp/servers/${server.id}/refresh`,
			''
		)
		expect(refreshed.status).toBe(200)
		const again = (await refreshed.json()) as { server: typeof server }
		expect(again.server.skippedToolCount).toBe(1)
	})

	it('stores the rejected listing on the "paused" refresh, then clears it on recovery', async () => {
		const created = await send(
			'POST',
			'/mcp/servers',
			JSON.stringify({
				name: 'Pause Helper',
				url: 'http://127.0.0.1:3333/paused',
				allowPrivateNetwork: true,
				allowPlaintext: true
			})
		)
		expect(created.status).toBe(201)
		const { server } = (await created.json()) as { server: { id: string } }

		const rejected = await send('POST', `/mcp/servers/${server.id}/refresh`, '')
		expect(rejected.status).toBe(502)
		const rejectedBody = (await rejected.json()) as { message: string }
		expect(rejectedBody.message).toContain('every tool was rejected')
		const paused = (await (
			await fetch(`${BASE}/mcp/servers/${server.id}`)
		).json()) as {
			server: {
				catalogState: string
				skippedToolCount: number
				lastError?: string
			}
		}
		expect(paused.server.catalogState).toBe('paused')
		expect(paused.server.skippedToolCount).toBe(1)
		expect(paused.server.lastError).toBe(
			'catalog_invalid_schema: mcp listing unavailable: catalog_invalid_schema: every tool was rejected: echo: input schema nests deeper than 32 levels'
		)

		const recovered = await send(
			'POST',
			`/mcp/servers/${server.id}/refresh`,
			''
		)
		expect(recovered.status).toBe(200)
		const active = (await recovered.json()) as {
			server: { catalogState: string; skippedToolCount: number }
		}
		expect(active.server.catalogState).toBe('active')
		expect(active.server.skippedToolCount).toBe(0)
	})

	it('clears a pause on an edit that changes the connection and recomputes the skipped list', async () => {
		const created = await send(
			'POST',
			'/mcp/servers',
			JSON.stringify({
				name: 'Edit Helper',
				url: 'http://127.0.0.1:3333/paused',
				allowPrivateNetwork: true,
				allowPlaintext: true
			})
		)
		expect(created.status).toBe(201)
		const { server } = (await created.json()) as { server: { id: string } }
		const rejected = await send('POST', `/mcp/servers/${server.id}/refresh`, '')
		expect(rejected.status).toBe(502)

		const edited = await send(
			'PATCH',
			`/mcp/servers/${server.id}`,
			JSON.stringify({
				url: 'http://127.0.0.1:3333/skipped',
				allowPrivateNetwork: true,
				allowPlaintext: true
			})
		)
		expect(edited.status).toBe(200)
		const body = (await edited.json()) as {
			server: {
				catalogState: string
				skippedToolCount: number
				skippedTools?: { name: string }[]
				lastError?: string
			}
		}
		expect(body.server.catalogState).toBe('active')
		expect(body.server.lastError).toBeUndefined()
		expect(body.server.skippedToolCount).toBe(1)
		expect(body.server.skippedTools?.map((tool) => tool.name)).toEqual([
			'deep_tool'
		])
	})
})
